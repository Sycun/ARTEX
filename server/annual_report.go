package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

const (
	defaultAnnualReportYear = 2026
	annualReportCacheTTL    = 5 * time.Minute
	annualTrafficTimeout    = 800 * time.Millisecond
)

type annualReportCacheEntry struct {
	report    db.AnnualReport
	expiresAt time.Time
}

func parseAnnualReportYear(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultAnnualReportYear, true
	}
	y, err := strconv.Atoi(s)
	if err != nil || y < 2020 || y > 2100 {
		return 0, false
	}
	return y, true
}

// annualSeenSettingKey is global outside enterprise mode and per user inside it,
// so one tenant marking the report seen does not hide it for another.
func annualSeenSettingKey(year int, actorID string) string {
	if actorID == "" {
		return db.AnnualReportSeenSettingKey(year)
	}
	return db.AnnualReportSeenSettingKey(year) + "_user_" + actorID
}

func annualTaskKey(ids []int64) string {
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

// annualRequestScope returns installation-wide counts outside enterprise mode.
// In enterprise mode counts are limited to VisibleTaskIDs for the signed-in
// actor (the selected project, when one is selected). Standalone chat and
// SQLite traffic, which have no task id, are omitted rather than summed
// across tenants.
func (s *Server) annualRequestScope(r *http.Request) (db.AnnualReportScope, string, string, error) {
	if !s.entMode || s.ent == nil {
		return db.AnnualReportScope{}, "global", "", nil
	}
	actor, ok := currentActor(r)
	if !ok {
		return db.AnnualReportScope{}, "", "", errAnnualUnauthorized
	}
	ids, err := s.ent.VisibleTaskIDs(r.Context(), actor)
	if err != nil {
		return db.AnnualReportScope{}, "", "", err
	}
	if ids == nil {
		ids = []int64{}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	key := "ent:" + actor.ID + ":" + actor.SessionProject + ":" + annualTaskKey(ids)
	return db.AnnualReportScope{Restrict: true, TaskIDs: ids}, key, actor.ID, nil
}

type annualAuthError struct{}

func (annualAuthError) Error() string { return "unauthorized" }

var errAnnualUnauthorized = annualAuthError{}

func (s *Server) getAnnualReport(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	year, ok := parseAnnualReportYear(r.URL.Query().Get("year"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid year")
		return
	}
	scope, cacheKey, actorID, err := s.annualRequestScope(r)
	if err != nil {
		if err == errAnnualUnauthorized {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	refresh := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true")

	now := time.Now()
	if !refresh {
		if cached, hit := s.loadAnnualReportCache(year, cacheKey, now); hit {
			s.applyAnnualSeen(year, actorID, &cached)
			writeJSON(w, http.StatusOK, cached)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	rep, err := s.m.pg.BuildAnnualReportScoped(ctx, year, now, time.Local, scope)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.applyAnnualSeen(year, actorID, rep)
	s.attachAnnualTraffic(ctx, scope, year, now, rep)

	s.storeAnnualReportCache(year, cacheKey, *rep, now.Add(annualReportCacheTTL))
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) applyAnnualSeen(year int, actorID string, rep *db.AnnualReport) {
	if s.m == nil || s.m.pg == nil || rep == nil {
		return
	}
	val, exists, err := s.m.pg.GetSetting(annualSeenSettingKey(year, actorID))
	if err != nil || !exists {
		rep.Seen = false
		return
	}
	v := strings.TrimSpace(strings.ToLower(val))
	rep.Seen = v == "1" || v == "true" || v == "yes"
}

func (s *Server) attachAnnualTraffic(ctx context.Context, scope db.AnnualReportScope, year int, now time.Time, rep *db.AnnualReport) {
	if rep == nil {
		return
	}
	tr := s.m.Traffic()
	if tr == nil {
		return
	}
	start, end := db.AnnualReportWindow(year, now, time.Local)
	tCtx, tCancel := context.WithTimeout(ctx, annualTrafficTimeout)
	defer tCancel()
	if scope.Restrict {
		// The SQLite index has no task id. Only the PostgreSQL traffic index
		// can be limited to visible tasks; otherwise omit the totals.
		pg, ok := tr.Store().(*traffic.PGStore)
		if !ok || pg == nil {
			return
		}
		ids := make([]string, len(scope.TaskIDs))
		for i, id := range scope.TaskIDs {
			ids[i] = strconv.FormatInt(id, 10)
		}
		n, err := pg.CountAnnualExchanges(tCtx, start, end, ids)
		if err != nil {
			return
		}
		rep.Traffic = db.AnnualTrafficStats{Available: true, HTTPExchanges: n, TotalRecords: n}
		return
	}
	httpCnt, nfCnt, dnsCnt, ok := tr.CountAnnualStats(tCtx, start.Unix(), end.Unix())
	if !ok {
		return
	}
	rep.Traffic = db.AnnualTrafficStats{
		Available:     true,
		HTTPExchanges: httpCnt,
		NetFlows:      nfCnt,
		DNSQueries:    dnsCnt,
		TotalRecords:  httpCnt + nfCnt + dnsCnt,
	}
}

func (s *Server) markAnnualReportSeen(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	var body struct {
		Year int `json:"year"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	}
	year := body.Year
	if year == 0 {
		year = defaultAnnualReportYear
	}
	if year < 2020 || year > 2100 {
		writeErr(w, http.StatusBadRequest, "invalid year")
		return
	}
	_, cacheKey, actorID, err := s.annualRequestScope(r)
	if err != nil {
		if err == errAnnualUnauthorized {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.m.pg.SetSetting(annualSeenSettingKey(year, actorID), "1"); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.markAnnualReportCacheSeen(year, cacheKey)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"year": year,
		"seen": true,
	})
}

func annualCacheMapKey(year int, scopeKey string) string {
	return strconv.Itoa(year) + "|" + scopeKey
}

func (s *Server) loadAnnualReportCache(year int, scopeKey string, now time.Time) (db.AnnualReport, bool) {
	s.annualMu.Lock()
	defer s.annualMu.Unlock()
	if s.annualCache == nil {
		return db.AnnualReport{}, false
	}
	entry, ok := s.annualCache[annualCacheMapKey(year, scopeKey)]
	if !ok || now.After(entry.expiresAt) {
		return db.AnnualReport{}, false
	}
	return entry.report, true
}

func (s *Server) storeAnnualReportCache(year int, scopeKey string, rep db.AnnualReport, expiresAt time.Time) {
	s.annualMu.Lock()
	defer s.annualMu.Unlock()
	if s.annualCache == nil {
		s.annualCache = make(map[string]annualReportCacheEntry)
	}
	s.annualCache[annualCacheMapKey(year, scopeKey)] = annualReportCacheEntry{
		report:    rep,
		expiresAt: expiresAt,
	}
}

func (s *Server) markAnnualReportCacheSeen(year int, scopeKey string) {
	s.annualMu.Lock()
	defer s.annualMu.Unlock()
	if s.annualCache == nil {
		return
	}
	key := annualCacheMapKey(year, scopeKey)
	if entry, ok := s.annualCache[key]; ok {
		entry.report.Seen = true
		s.annualCache[key] = entry
	}
}

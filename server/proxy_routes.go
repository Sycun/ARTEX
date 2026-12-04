package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

const settingContainerProxyRoutes = "proxy_container_routes_json"

// ContainerProxyRoute persists a per-scope (task / session) upstream proxy override.
type ContainerProxyRoute struct {
	Scope       string `json:"scope"`                   // task, session
	OwnerID     string `json:"owner_id"`                // task ID or session ID
	Mode        string `json:"mode"`                    // inherit, direct, pool, proxy
	ProxyPoolID string `json:"proxy_pool_id,omitempty"` // optional proxy pool entry ID
	ProxyURL    string `json:"proxy_url,omitempty"`     // raw custom URL in storage; masked in API output
	Note        string `json:"note,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// ProxyRouteInput is the shared request payload for setting a task/session/schedule proxy route.
type ProxyRouteInput struct {
	Mode        string `json:"mode"`
	ProxyPoolID string `json:"proxy_pool_id,omitempty"`
	ProxyURL    string `json:"proxy_url,omitempty"`
	Note        string `json:"note,omitempty"`
}

type proxyRouteRuntime struct {
	mu     sync.RWMutex
	routes map[string]ContainerProxyRoute // key: "scope:owner_id"
}

func (s *Server) ensureRouteRuntime() *proxyRouteRuntime {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.proxyRoutes == nil {
		s.proxyRoutes = &proxyRouteRuntime{
			routes: map[string]ContainerProxyRoute{},
		}
	}
	return s.proxyRoutes
}

func (s *Server) initProxyRoutes() {
	rt := s.ensureRouteRuntime()
	if s.m != nil && s.m.pg != nil {
		if raw, ok, err := s.m.pg.GetSetting(settingContainerProxyRoutes); err == nil && ok && strings.TrimSpace(raw) != "" {
			var list []ContainerProxyRoute
			if json.Unmarshal([]byte(raw), &list) == nil {
				rt.mu.Lock()
				for _, r := range list {
					if r.Scope != "" && r.OwnerID != "" {
						rt.routes[r.Scope+":"+r.OwnerID] = r
					}
				}
				rt.mu.Unlock()
			}
		}
	}
	if s.m != nil && s.m.traffic != nil {
		s.m.traffic.SetUpstreamResolver(s.resolveContainerUpstream)
	}
}

func (s *Server) resolvePoolEntryByIDOrName(ref string) (string, string) {
	ref = strings.TrimSpace(ref)
	if ref == "" || s.m == nil {
		return "", ""
	}
	entries := s.m.proxyPoolEntries()
	for _, e := range entries {
		if e.ID == ref {
			return e.ID, strings.TrimSpace(e.RawURL)
		}
	}
	for _, e := range entries {
		if name := strings.TrimSpace(e.Name); name != "" && strings.EqualFold(name, ref) {
			return e.ID, strings.TrimSpace(e.RawURL)
		}
	}
	return "", ""
}

func (s *Server) resolvePoolEntryRawURL(poolID string) string {
	_, raw := s.resolvePoolEntryByIDOrName(poolID)
	return raw
}

func (s *Server) resolveRouteEffectiveRawURL(r ContainerProxyRoute) string {
	switch strings.ToLower(strings.TrimSpace(r.Mode)) {
	case "pool":
		if s.m == nil {
			return ""
		}
		_, raw := s.m.ActivePoolRawURL()
		return raw
	case "proxy":
		if r.ProxyPoolID != "" {
			if raw := s.resolvePoolEntryRawURL(r.ProxyPoolID); raw != "" {
				return raw
			}
		}
		return strings.TrimSpace(r.ProxyURL)
	default:
		return ""
	}
}

func (s *Server) resolveContainerUpstream(src traffic.SourceIdentity) (*url.URL, bool) {
	if src.Scope == "" || src.OwnerID == "" {
		return nil, false
	}
	rt := s.ensureRouteRuntime()
	rt.mu.RLock()
	r, ok := rt.routes[src.Scope+":"+src.OwnerID]
	rt.mu.RUnlock()
	if !ok {
		return nil, false
	}
	switch strings.ToLower(strings.TrimSpace(r.Mode)) {
	case "direct":
		return nil, true
	case "pool", "proxy":
		raw := s.resolveRouteEffectiveRawURL(r)
		if raw == "" {
			return nil, false
		}
		u, err := traffic.ValidateProxyURL(raw)
		if err != nil {
			return nil, false
		}
		return u, true
	default:
		return nil, false
	}
}

// proxyAddrForScope returns the proxy URL an agent (Worker/Planner/MainAgent/ChatAgent)
// should use for a specific scope ("task" or "session") and owner ID:
//   - When traffic capture is ON, it returns the recording proxy URL tagged with
//     FormatProxyContextURL so go-mitmproxy routes upstream per scope/owner and
//     strips the internal tag before forwarding to targets.
//   - When traffic capture is OFF, it resolves any explicit per-scope route
//     (direct -> "", pool/proxy -> resolved node/custom URL) and falls back to
//     the global egress proxy.
func (s *Server) proxyAddrForScope(scope, ownerID string) string {
	if s == nil || s.m == nil {
		return ""
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	ownerID = strings.TrimSpace(ownerID)
	if s.m.TrafficEnabled() && s.m.traffic != nil {
		base := s.m.traffic.ProxyAddr()
		if scope == "" || ownerID == "" {
			return base
		}
		return traffic.FormatProxyContextURL(base, traffic.SourceIdentity{
			Scope:   scope,
			OwnerID: ownerID,
		})
	}
	if scope != "" && ownerID != "" {
		rt := s.ensureRouteRuntime()
		rt.mu.RLock()
		r, ok := rt.routes[scope+":"+ownerID]
		rt.mu.RUnlock()
		if ok {
			switch strings.ToLower(strings.TrimSpace(r.Mode)) {
			case "direct":
				return ""
			case "pool", "proxy":
				if raw := s.resolveRouteEffectiveRawURL(r); raw != "" {
					return raw
				}
				if strings.EqualFold(strings.TrimSpace(r.Mode), "pool") {
					return ""
				}
			}
		}
	}
	return s.m.GlobalProxy()
}

type proxyRouteValidationError struct {
	code   string
	msg    string
	params map[string]any
}

func (e *proxyRouteValidationError) Error() string { return e.msg }

func writeProxyRouteErr(w http.ResponseWriter, status int, err error) {
	if verr, ok := err.(*proxyRouteValidationError); ok && verr.code != "" {
		writeProductError(w, status, verr.code, verr.msg, verr.params)
		return
	}
	writeErr(w, status, err.Error())
}

func (s *Server) validateAndNormalizeProxyRoute(req ProxyRouteInput, prev *ContainerProxyRoute) (ContainerProxyRoute, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "inherit"
	}
	if mode != "inherit" && mode != "direct" && mode != "pool" && mode != "proxy" {
		return ContainerProxyRoute{}, &proxyRouteValidationError{
			code: "proxy_route_invalid_mode",
			msg:  "mode must be inherit, direct, pool, or proxy",
		}
	}
	route := ContainerProxyRoute{
		Mode:        mode,
		ProxyPoolID: strings.TrimSpace(req.ProxyPoolID),
		ProxyURL:    strings.TrimSpace(req.ProxyURL),
		Note:        strings.TrimSpace(req.Note),
		UpdatedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	switch mode {
	case "inherit", "direct":
		route.ProxyPoolID = ""
		route.ProxyURL = ""
	case "pool":
		var raw string
		if s.m != nil {
			_, raw = s.m.ActivePoolRawURL()
		}
		if raw == "" {
			return ContainerProxyRoute{}, &proxyRouteValidationError{
				code: "proxy_pool_no_available_nodes",
				msg:  "代理池暂无可用节点，请先在代理设置中添加并启用节点",
			}
		}
		route.ProxyPoolID = ""
		route.ProxyURL = ""
	case "proxy":
		if route.ProxyPoolID != "" {
			id, raw := s.resolvePoolEntryByIDOrName(route.ProxyPoolID)
			if raw == "" {
				return ContainerProxyRoute{}, &proxyRouteValidationError{
					code:   "proxy_pool_node_not_found",
					msg:    fmt.Sprintf("proxy_pool_id %q not found", route.ProxyPoolID),
					params: map[string]any{"id": route.ProxyPoolID},
				}
			}
			route.ProxyPoolID = id
			route.ProxyURL = ""
		} else {
			if strings.Contains(route.ProxyURL, "***") && prev != nil && prev.ProxyURL != "" {
				route.ProxyURL = prev.ProxyURL
			}
			if _, err := traffic.ValidateProxyURL(route.ProxyURL); err != nil {
				return ContainerProxyRoute{}, &proxyRouteValidationError{
					code:   "proxy_route_invalid_url",
					msg:    err.Error(),
					params: map[string]any{"detail": err.Error()},
				}
			}
		}
	}
	return route, nil
}

func (s *Server) setContainerProxyRoute(scope, ownerID string, req ProxyRouteInput) (ContainerProxyRoute, error) {
	scope = strings.ToLower(strings.TrimSpace(scope))
	ownerID = strings.TrimSpace(ownerID)
	if (scope != "task" && scope != "session") || ownerID == "" {
		return ContainerProxyRoute{}, &proxyRouteValidationError{
			code: "proxy_route_invalid_target",
			msg:  "invalid scope or owner_id (scope must be task or session)",
		}
	}
	rt := s.ensureRouteRuntime()
	key := scope + ":" + ownerID
	rt.mu.RLock()
	var prevPtr *ContainerProxyRoute
	if prev, ok := rt.routes[key]; ok {
		cp := prev
		prevPtr = &cp
	}
	rt.mu.RUnlock()

	route, err := s.validateAndNormalizeProxyRoute(req, prevPtr)
	if err != nil {
		return ContainerProxyRoute{}, err
	}
	route.Scope = scope
	route.OwnerID = ownerID

	if route.Mode == "inherit" {
		rt.mu.Lock()
		delete(rt.routes, key)
		err := s.saveContainerProxyRoutesLocked(rt)
		rt.mu.Unlock()
		if err != nil {
			return ContainerProxyRoute{}, err
		}
		return ContainerProxyRoute{Scope: scope, OwnerID: ownerID, Mode: "inherit"}, nil
	}

	rt.mu.Lock()
	rt.routes[key] = route
	err = s.saveContainerProxyRoutesLocked(rt)
	rt.mu.Unlock()
	if err != nil {
		return ContainerProxyRoute{}, err
	}
	return s.maskedRouteView(route), nil
}

func (s *Server) effectiveProxyDisplay(route *ContainerProxyRoute) (effective string, globalDisplay string) {
	var globalRaw string
	if s.m != nil {
		globalRaw = strings.TrimSpace(s.m.GlobalProxy())
	}
	globalDisplay = "direct"
	if globalRaw != "" {
		globalDisplay = maskSecrets(globalRaw)
	}
	if route == nil || route.Mode == "" || route.Mode == "inherit" {
		return globalDisplay, globalDisplay
	}
	if route.Mode == "direct" {
		return "direct", globalDisplay
	}
	if raw := s.resolveRouteEffectiveRawURL(*route); raw != "" {
		return maskSecrets(raw), globalDisplay
	}
	if route.Mode == "pool" {
		return "direct", globalDisplay
	}
	return globalDisplay, globalDisplay
}

func (s *Server) containerProxyRouteView(scope, ownerID string) (containerRouteStatusItem, string) {
	scope = strings.ToLower(strings.TrimSpace(scope))
	ownerID = strings.TrimSpace(ownerID)
	rt := s.ensureRouteRuntime()
	rt.mu.RLock()
	existing, ok := rt.routes[scope+":"+ownerID]
	rt.mu.RUnlock()
	item := containerRouteStatusItem{
		Scope:   scope,
		OwnerID: ownerID,
		Mode:    "inherit",
	}
	var rPtr *ContainerProxyRoute
	if ok {
		cp := existing
		rPtr = &cp
		item.Mode = existing.Mode
		item.ProxyPoolID = existing.ProxyPoolID
		item.ProxyURL = maskSecrets(existing.ProxyURL)
		item.Note = existing.Note
		item.UpdatedAt = existing.UpdatedAt
	}
	eff, globalDisplay := s.effectiveProxyDisplay(rPtr)
	item.EffectiveProxy = eff
	return item, globalDisplay
}

func (s *Server) saveContainerProxyRoutesLocked(rt *proxyRouteRuntime) error {
	if s.m == nil || s.m.pg == nil {
		return nil
	}
	list := make([]ContainerProxyRoute, 0, len(rt.routes))
	for _, r := range rt.routes {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Scope != list[j].Scope {
			return list[i].Scope < list[j].Scope
		}
		return list[i].OwnerID < list[j].OwnerID
	})
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return s.m.pg.SetSetting(settingContainerProxyRoutes, string(b))
}

func (s *Server) maskedRouteView(r ContainerProxyRoute) ContainerProxyRoute {
	out := r
	if out.ProxyURL != "" {
		out.ProxyURL = maskSecrets(out.ProxyURL)
	}
	return out
}

type containerRouteStatusItem struct {
	Scope          string `json:"scope"`
	OwnerID        string `json:"owner_id"`
	ContainerName  string `json:"container_name,omitempty"`
	ContainerID    string `json:"container_id,omitempty"`
	State          string `json:"state,omitempty"`
	IP             string `json:"ip,omitempty"`
	Mode           string `json:"mode"` // inherit, direct, pool, proxy
	ProxyPoolID    string `json:"proxy_pool_id,omitempty"`
	ProxyURL       string `json:"proxy_url,omitempty"`
	EffectiveProxy string `json:"effective_proxy"`
	Note           string `json:"note,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

func (s *Server) applyTaskProxyDTO(dto *TaskDTO) {
	if dto == nil || dto.ID == "" {
		return
	}
	item, _ := s.containerProxyRouteView("task", dto.ID)
	dto.ProxyRoute = &TaskProxyRouteDTO{
		Mode:           item.Mode,
		ProxyPoolID:    item.ProxyPoolID,
		ProxyURL:       item.ProxyURL,
		EffectiveProxy: item.EffectiveProxy,
	}
}

// GET /api/proxy/routes
func (s *Server) getProxyRoutes(w http.ResponseWriter, _ *http.Request) {
	rt := s.ensureRouteRuntime()
	rt.mu.RLock()
	routesMap := make(map[string]ContainerProxyRoute, len(rt.routes))
	for k, v := range rt.routes {
		routesMap[k] = v
	}
	rt.mu.RUnlock()

	var globalRaw string
	if s.m != nil {
		globalRaw = strings.TrimSpace(s.m.GlobalProxy())
	}
	globalDisplay := "direct"
	if globalRaw != "" {
		globalDisplay = maskSecrets(globalRaw)
	}

	items := make([]containerRouteStatusItem, 0, len(routesMap))
	routesList := make([]ContainerProxyRoute, 0, len(routesMap))
	for _, route := range routesMap {
		cp := route
		eff, _ := s.effectiveProxyDisplay(&cp)
		items = append(items, containerRouteStatusItem{
			Scope:          route.Scope,
			OwnerID:        route.OwnerID,
			State:          "configured",
			Mode:           route.Mode,
			ProxyPoolID:    route.ProxyPoolID,
			ProxyURL:       maskSecrets(route.ProxyURL),
			EffectiveProxy: eff,
			Note:           route.Note,
			UpdatedAt:      route.UpdatedAt,
		})
		routesList = append(routesList, s.maskedRouteView(route))
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Scope != items[j].Scope {
			return items[i].Scope < items[j].Scope
		}
		return items[i].OwnerID < items[j].OwnerID
	})
	sort.Slice(routesList, func(i, j int) bool {
		if routesList[i].Scope != routesList[j].Scope {
			return routesList[i].Scope < routesList[j].Scope
		}
		return routesList[i].OwnerID < routesList[j].OwnerID
	})

	writeJSON(w, 200, map[string]any{
		"global_proxy": globalDisplay,
		"routes":       routesList,
		"containers":   items,
	})
}

// GET /api/proxy/routes/{scope}/{owner_id}
func (s *Server) getProxyRoute(w http.ResponseWriter, r *http.Request) {
	scope := strings.ToLower(strings.TrimSpace(r.PathValue("scope")))
	ownerID := strings.TrimSpace(r.PathValue("owner_id"))
	if (scope != "task" && scope != "session") || ownerID == "" {
		writeProductError(w, http.StatusBadRequest, "proxy_route_invalid_target", "invalid scope or owner_id (scope must be task or session)", nil)
		return
	}
	item, globalDisplay := s.containerProxyRouteView(scope, ownerID)
	writeJSON(w, 200, map[string]any{
		"scope":           item.Scope,
		"owner_id":        item.OwnerID,
		"mode":            item.Mode,
		"proxy_pool_id":   item.ProxyPoolID,
		"proxy_url":       item.ProxyURL,
		"effective_proxy": item.EffectiveProxy,
		"global_proxy":    globalDisplay,
		"note":            item.Note,
		"updated_at":      item.UpdatedAt,
	})
}

// PUT /api/proxy/routes/{scope}/{owner_id}
func (s *Server) putProxyRoute(w http.ResponseWriter, r *http.Request) {
	scope := strings.ToLower(strings.TrimSpace(r.PathValue("scope")))
	ownerID := strings.TrimSpace(r.PathValue("owner_id"))
	var req ProxyRouteInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	route, err := s.setContainerProxyRoute(scope, ownerID, req)
	if err != nil {
		if _, ok := err.(*proxyRouteValidationError); ok {
			writeProxyRouteErr(w, http.StatusBadRequest, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, 200, route)
}

// DELETE /api/proxy/routes/{scope}/{owner_id}
func (s *Server) deleteProxyRoute(w http.ResponseWriter, r *http.Request) {
	scope := strings.ToLower(strings.TrimSpace(r.PathValue("scope")))
	ownerID := strings.TrimSpace(r.PathValue("owner_id"))
	if scope == "" || ownerID == "" {
		writeErr(w, http.StatusBadRequest, "missing scope or owner_id")
		return
	}
	rt := s.ensureRouteRuntime()
	rt.mu.Lock()
	delete(rt.routes, scope+":"+ownerID)
	err := s.saveContainerProxyRoutesLocked(rt)
	rt.mu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": scope + ":" + ownerID})
}

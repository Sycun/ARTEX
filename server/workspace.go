package server

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Workspace file manager — browse / view / edit / download / upload / delete the
// shared work dir (s.m.dir), where all agents write their artifacts. Every path is
// confined to the work dir root (traversal via ".." is neutralised). All routes sit
// behind requireAuth (see Handler()).

const (
	maxWorkspaceRead   = 2 << 20   // 2 MiB: files bigger than this aren't inlined for view/edit (download instead)
	maxWorkspaceUpload = 512 << 20 // 512 MiB per upload request
)

// workspaceDeniedPrefixes are platform-internal subtrees under the data dir
// that the workspace file manager must never expose.
var workspaceDeniedPrefixes = []string{
	"traffic/_ca",
	"traffic/_index",
	"traffic/_blobs",
	"archives",
	"restricted",
	"transcripts",
	"noa",
	".delete-staging",
}

func workspaceRelDenied(rel string) bool {
	rel = filepath.ToSlash(strings.TrimPrefix(filepath.Clean("/"+rel), "/"))
	if rel == "" || rel == "." {
		return false
	}
	segs := strings.Split(rel, "/")
	for i, seg := range segs {
		segs[i] = strings.ToLower(strings.TrimRight(seg, ". "))
	}
	norm := strings.Join(segs, "/")
	for _, p := range workspaceDeniedPrefixes {
		if norm == p || strings.HasPrefix(norm, p+"/") {
			return true
		}
	}
	// Also cover per-source .delete-staging-* directories next to tasks/spill/transcripts.
	for _, seg := range segs {
		if strings.HasPrefix(seg, ".delete-staging") {
			return true
		}
	}
	return false
}

// wsResolve maps a user-supplied relative path to an absolute path INSIDE the work
// dir. It returns ok=false if the path would escape the root. filepath.Clean on a
// rooted copy collapses any ".." so nothing can climb above the root.
func (s *Server) wsResolve(rel string) (string, bool) {
	base := filepath.Clean(s.m.dir)
	rel = strings.TrimPrefix(strings.TrimSpace(rel), "/")
	clean := filepath.Clean("/" + rel) // e.g. "/a/../../etc" → "/etc" (still rooted at "/")
	if workspaceRelDenied(clean) {
		return "", false
	}
	abs := filepath.Clean(filepath.Join(base, clean))
	if abs != base && !strings.HasPrefix(abs, base+string(os.PathSeparator)) {
		return "", false
	}
	return abs, true
}

// wsRel renders an absolute path back as a workspace-relative path (forward slashes).
func (s *Server) wsRel(abs string) string {
	base := filepath.Clean(s.m.dir)
	rel, err := filepath.Rel(base, abs)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

type wsEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // unix millis
}

// GET /api/workspace/list?path=<rel>
func (s *Server) wsList(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	root, rel, err := s.openWorkRoot(abs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	dir, err := root.Open(rel)
	if err != nil {
		writeErr(w, 404, "路径不存在")
		return
	}
	defer dir.Close()
	fi, err := dir.Stat()
	if err != nil || !fi.IsDir() {
		writeErr(w, 400, "不是目录")
		return
	}
	ents, err := dir.ReadDir(-1)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := make([]wsEntry, 0, len(ents))
	for _, e := range ents {
		entryRel := s.wsRel(filepath.Join(abs, e.Name()))
		if workspaceRelDenied(entryRel) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, wsEntry{
			Name:  e.Name(),
			Path:  entryRel,
			Dir:   e.IsDir(),
			Size:  info.Size(),
			MTime: info.ModTime().UnixMilli(),
		})
	}
	// 目录在前，各自按名称排序。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "entries": out})
}

// GET /api/workspace/read?path=<rel> — inline text for view/edit. Binary or oversize
// files return {binary:true}/{too_large:true} with no content (use download instead).
func (s *Server) wsRead(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	root, rel, err := s.openWorkRoot(abs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	fi, err := root.Lstat(rel)
	if err != nil {
		writeErr(w, 404, "文件不存在")
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		writeErr(w, 400, "拒绝读取符号链接")
		return
	}
	if fi.IsDir() {
		writeErr(w, 400, "是目录，不能作为文件读取")
		return
	}
	if !fi.Mode().IsRegular() {
		writeErr(w, 400, "拒绝读取非常规文件")
		return
	}
	f, err := root.Open(rel)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(fi, opened) {
		writeErr(w, 400, "读取期间文件发生变化")
		return
	}
	writeTextFile(w, rel, f, opened.Size())
}

// POST /api/workspace/write  {path, content} — create/overwrite a text file.
func (s *Server) wsWrite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	abs, ok := s.wsResolve(req.Path)
	if !ok || abs == filepath.Clean(s.m.dir) {
		writeErr(w, 400, "非法路径")
		return
	}
	root, rel, err := s.openWorkRoot(abs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	if err := writeRootFile(root, rel, []byte(req.Content)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": rel})
}

// POST /api/workspace/mkdir  {path}
func (s *Server) wsMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	abs, ok := s.wsResolve(req.Path)
	if !ok || abs == filepath.Clean(s.m.dir) {
		writeErr(w, 400, "非法路径")
		return
	}
	root, rel, err := s.openWorkRoot(abs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	if err := ensureRootRealDir(root, rel, 0o755); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": rel})
}

// DELETE /api/workspace/delete?path=<rel> — removes a file or a directory tree
// (confined to the work dir; the root itself can't be deleted).
func (s *Server) wsDelete(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	if abs == filepath.Clean(s.m.dir) {
		writeErr(w, 400, "不能删除工作区根目录")
		return
	}
	root, rel, err := s.openWorkRoot(abs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	fi, err := root.Lstat(rel)
	if err != nil {
		writeErr(w, 404, "路径不存在")
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if err := root.Remove(rel); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if err := root.RemoveAll(rel); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// GET /api/workspace/download?path=<rel> — stream a file as an attachment.
func (s *Server) wsDownload(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	root, rel, err := s.openWorkRoot(abs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	fi, err := root.Lstat(rel)
	if err != nil || !fi.Mode().IsRegular() {
		writeErr(w, 404, "文件不存在")
		return
	}
	f, err := root.Open(rel)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(fi, opened) {
		writeErr(w, 400, "下载期间文件发生变化")
		return
	}
	name := filepath.Base(abs)
	// RFC 5987 filename* keeps non-ASCII names intact; plain filename is the fallback.
	setFileDisposition(w, "attachment", name)
	http.ServeContent(w, r, name, opened.ModTime(), f)
}

// GET /api/workspace/preview?path=<rel> — serve an image inline for report
// Markdown. Unlike download, this uses an inline content disposition so a
// report can render a saved browser screenshot with a normal Markdown image URL.
func (s *Server) wsPreview(w http.ResponseWriter, r *http.Request) {
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	abs, ok := s.wsResolve(rawPath)
	if filepath.IsAbs(rawPath) {
		base := filepath.Clean(s.m.dir)
		candidate := filepath.Clean(rawPath)
		ok = candidate == base || strings.HasPrefix(candidate, base+string(os.PathSeparator))
		if ok {
			abs = candidate
		}
	}
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	root, err := os.OpenRoot(s.m.dir)
	if err != nil {
		writeErr(w, 500, "打开工作目录失败: "+err.Error())
		return
	}
	defer root.Close()
	var rel string
	if rel = s.wsRel(abs); rel != "" {
		if parent := filepath.Dir(rel); parent != "." {
			if verifyRootRealDir(root, parent) != nil {
				rel = ""
			}
		}
	}
	var fi os.FileInfo
	if rel != "" && !workspaceRelDenied(rel) {
		fi, err = root.Lstat(rel)
	} else {
		err = os.ErrNotExist
	}
	// Reports use the workspace-relative canonical path
	// findings/screenshots/finding-<node>-step-<n>.png, while the files live
	// under the per-conversation session directory. Resolve that exact suffix
	// in the newest matching session so the links stay portable across reports.
	if (err != nil || fi == nil || !fi.Mode().IsRegular()) && !filepath.IsAbs(rawPath) {
		if fallback, found := s.findSessionPreview(rawPath); found {
			abs = fallback
			rel = s.wsRel(abs)
			fi, err = root.Lstat(rel)
		}
	}
	if err != nil || fi == nil || !fi.Mode().IsRegular() {
		writeErr(w, 404, "文件不存在")
		return
	}
	ext := strings.ToLower(filepath.Ext(abs))
	if ext != ".png" && ext != ".jpg" && ext != ".jpeg" && ext != ".webp" && ext != ".gif" {
		writeErr(w, 415, "仅支持图片预览")
		return
	}
	f, err := root.Open(rel)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(fi, opened) {
		writeErr(w, 404, "文件不存在")
		return
	}
	if s.m.pg.GetBool(settingScreenshotTimestamp, defaultScreenshotTimestamp) {
		rawRel := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(rawPath), "/"))
		relSlash := filepath.ToSlash(rel)
		if strings.HasPrefix(rawRel, "findings/screenshots/") || strings.HasPrefix(relSlash, "findings/screenshots/") || strings.Contains(relSlash, "/findings/screenshots/") {
			w.Header().Set("X-Report-Screenshot-Timestamp", reportScreenshotTimestamp(opened.ModTime()))
		}
	}
	w.Header().Set("Content-Disposition", "inline; filename=\""+sanitizeFilename(filepath.Base(abs))+"\"")
	http.ServeContent(w, r, filepath.Base(abs), opened.ModTime(), f)
}

func reportScreenshotTimestamp(t time.Time) string {
	return t.In(time.FixedZone("CST", 8*60*60)).Format("2006-01-02 15:04:05")
}

func (s *Server) findSessionPreview(rawPath string) (string, bool) {
	rel := filepath.Clean(strings.TrimPrefix(strings.TrimSpace(rawPath), "/"))
	const prefix = "findings" + string(os.PathSeparator) + "screenshots" + string(os.PathSeparator)
	if rel == "." || !strings.HasPrefix(rel, prefix) || strings.Contains(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	root := filepath.Clean(s.m.dir)
	var matches []string
	for _, sub := range []string{"sessions", "tasks"} {
		if found, err := filepath.Glob(filepath.Join(root, sub, "*", filepath.FromSlash(rel))); err == nil {
			matches = append(matches, found...)
		}
	}
	if len(matches) == 0 {
		return "", false
	}
	var newest string
	var newestTime int64
	for _, candidate := range matches {
		info, statErr := os.Stat(candidate)
		if statErr != nil || info.IsDir() {
			continue
		}
		mtime := info.ModTime().UnixNano()
		if newest == "" || mtime > newestTime {
			newest, newestTime = candidate, mtime
		}
	}
	return newest, newest != ""
}

// archiveFindingScreenshots materializes report-referenced screenshots in the
// task workspace. Browser runs use per-session working directories, while
// reports intentionally use the portable findings/screenshots/ path.
func (s *Server) archiveFindingScreenshots(taskID int64, markdown string) error {
	if taskID <= 0 {
		return nil
	}
	for _, match := range screenshotMarkdownLink.FindAllStringSubmatch(markdown, -1) {
		raw := strings.TrimSpace(match[2])
		rel := filepath.Clean(strings.TrimPrefix(raw, "/"))
		const prefix = "findings" + string(os.PathSeparator) + "screenshots" + string(os.PathSeparator)
		if !strings.HasPrefix(rel, prefix) || strings.Contains(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		target := filepath.Join(s.m.dir, "tasks", fmt.Sprint(taskID), rel)
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			continue
		}
		source, ok := s.resolveSessionScreenshot(rel)
		if !ok {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		in, err := os.Open(source)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err == nil {
			_, err = io.Copy(out, in)
		}
		_ = in.Close()
		_ = out.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) resolveSessionScreenshot(rel string) (string, bool) {
	base := filepath.Clean(s.m.dir)
	var matches []string
	for _, pattern := range []string{
		filepath.Join(base, "sessions", "*", rel),
		filepath.Join(base, "tasks", "*", "*", rel),
	} {
		if m, err := filepath.Glob(pattern); err == nil {
			matches = append(matches, m...)
		}
	}
	if len(matches) == 0 {
		return "", false
	}
	var newest string
	var newestTime int64
	for _, candidate := range matches {
		info, statErr := os.Stat(candidate)
		if statErr != nil || info.IsDir() {
			continue
		}
		if newest == "" || info.ModTime().UnixNano() > newestTime {
			newest, newestTime = candidate, info.ModTime().UnixNano()
		}
	}
	return newest, newest != ""
}

// POST /api/workspace/upload?path=<dir> — multipart form field "file" (one or more).
func (s *Server) wsUpload(w http.ResponseWriter, r *http.Request) {
	dirAbs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	root, rel, err := s.openWorkRoot(dirAbs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	if rel == "" {
		rel = "."
	}
	fi, err := root.Lstat(rel)
	if rel != "." {
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			writeErr(w, 400, "目标目录不存在")
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWorkspaceUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, 400, "解析上传失败或超出大小限制："+err.Error())
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "缺少上传文件(表单字段 file)")
		return
	}
	saved := 0
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		destRel := name
		if rel != "." {
			destRel = filepath.Join(rel, name)
		}
		if err := ensureRootRealDir(root, filepath.Dir(destRel), 0o755); err != nil {
			writeErr(w, 500, safeFSErr(err))
			return
		}
		if _, err := saveRootUploadOverwrite(root, destRel, hdr); err != nil {
			writeErr(w, 500, safeFSErr(err))
			return
		}
		saved++
	}
	writeJSON(w, 200, map[string]any{"uploaded": saved})
}

// sanitizeFilename strips characters unsafe for a Content-Disposition filename token.
func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\"", "")
	name = strings.ReplaceAll(name, "\\", "")
	name = strings.ReplaceAll(name, "\n", "")
	name = strings.ReplaceAll(name, "\r", "")
	return name
}

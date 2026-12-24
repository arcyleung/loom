package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"loom/internal/event"
	"loom/internal/fleet"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// File upload into an agent's working directory (drag and drop onto an agent
// in the sidebar).

const (
	// MaxUploadBytes caps one upload request (all files plus multipart
	// overhead). The UI checks the same limit (UPLOAD_MAX in web.go) before
	// sending.
	MaxUploadBytes = 100 << 20
	// maxUploadFiles caps the number of files in one request.
	maxUploadFiles = 64
	// uploadTimeout bounds the copy to the site.
	uploadTimeout = 15 * time.Minute
)

// upload serves POST /api/v1/sites/{site}/upload?socket_id=..&pane_id=..
// with a multipart body of "file" parts. The target directory is the pane's
// current working directory from the latest discovery, never a client path.
// Files are staged in a private temp dir on the head (removed afterwards) and
// copied with scp; existing remote files are never overwritten.
func (s *Server) upload(w http.ResponseWriter, r *http.Request, siteID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	site, pane, ok := s.Manager.LookupAgentPane(siteID, q.Get("socket_id"), q.Get("pane_id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "target_stale", "message": "agent pane not found; refresh and try again"})
		return
	}
	cwd := pane.CWD
	if cwd == "" || !path.IsAbs(cwd) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "cwd_unknown", "message": "the agent's working directory is not known yet"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "multipart_required"})
		return
	}
	stage, err := os.MkdirTemp("", "loom-upload-")
	if err != nil {
		s.Log.Error("upload: temp dir", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "staging_failed"})
		return
	}
	defer os.RemoveAll(stage)

	// results keeps the request order; staged[i] is the result index of files[i].
	var results []fleet.UploadResult
	var files []fleet.UploadFile
	var staged []int
	seen := map[string]bool{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			uploadBodyError(w, err)
			return
		}
		raw, isFile := partFileName(part)
		if part.FormName() != "file" || !isFile {
			part.Close()
			continue
		}
		name, nameErr := fleet.SanitizeUploadName(raw)
		if nameErr == nil && seen[name] {
			nameErr = fmt.Errorf("duplicate file name in this upload")
		}
		if nameErr != nil {
			part.Close()
			results = append(results, fleet.UploadResult{Name: printableName(raw), Status: fleet.UploadFailed, Error: nameErr.Error()})
			continue
		}
		if len(files) >= maxUploadFiles {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "too_many_files", "message": fmt.Sprintf("at most %d files per upload", maxUploadFiles)})
			return
		}
		seen[name] = true
		local := filepath.Join(stage, strconv.Itoa(len(files)))
		size, err := stageFile(local, part)
		part.Close()
		if err != nil {
			uploadBodyError(w, err)
			return
		}
		files = append(files, fleet.UploadFile{Name: name, LocalPath: local, Size: size})
		staged = append(staged, len(results))
		results = append(results, fleet.UploadResult{Name: name, Size: size})
	}
	if len(results) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no_files"})
		return
	}
	var copyErr error
	if len(files) > 0 {
		copier := s.Uploader
		if copier == nil {
			copier = s.Manager.Copier()
		}
		// Finish the copy even if the browser goes away, so remote cleanup runs.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), uploadTimeout)
		res, err := copier.Upload(ctx, site, cwd, files)
		cancel()
		if err == nil && len(res) != len(files) {
			err = fmt.Errorf("copier returned %d results for %d files", len(res), len(files))
		}
		if pane.CWDDeleted && errors.Is(err, fleet.ErrUploadDirMissing) {
			err = errCWDDeleted{cwd}
		}
		copyErr = err
		for i, ri := range staged {
			if err != nil {
				results[ri].Status, results[ri].Error = fleet.UploadFailed, err.Error()
			} else {
				results[ri].Status, results[ri].Error = res[i].Status, res[i].Error
			}
		}
	}
	agentID := fleet.SessionNodeID(site.ID, pane.Socket, pane.SessionName)
	s.logUpload(site, agentID, pane, cwd, results)
	body := map[string]any{"schema": "loom.v1", "site_id": site.ID, "agent_id": agentID, "cwd": cwd, "results": results}
	if pane.CWDDeleted {
		body["cwd_deleted"] = true
	}
	var deleted errCWDDeleted
	switch {
	case errors.As(copyErr, &deleted):
		body["error"], body["message"] = "cwd_deleted", copyErr.Error()
		writeJSON(w, http.StatusConflict, body)
		return
	case copyErr != nil:
		body["error"], body["message"] = "upload_failed", copyErr.Error()
		writeJSON(w, http.StatusBadGateway, body)
		return
	case pane.CWDDeleted && len(files) > 0:
		body["notice"] = "the agent's working directory was deleted and a directory now exists at the same path; the files went there: " + cwd
	}
	writeJSON(w, http.StatusOK, body)
}

// errCWDDeleted means the pane's working directory was deleted (Linux showed
// it as "<path> (deleted)") and nothing exists at that path any more, so
// there is nowhere sensible to put the files. This also happens when the
// directory's filesystem was remounted: the kernel then reports the path
// relative to the old mount, which need not exist.
type errCWDDeleted struct{ cwd string }

func (e errCWDDeleted) Error() string {
	return "the agent's working directory was deleted: " + e.cwd + "; cd the agent somewhere that exists"
}

// partFileName returns the raw filename parameter. mime/multipart's
// Part.FileName applies filepath.Base, which would hide "../x" from the
// sanitizer, so the header is parsed here.
func partFileName(p *multipart.Part) (string, bool) {
	_, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
	if err != nil {
		return "", false
	}
	name, ok := params["filename"]
	return name, ok
}

func stageFile(local string, src io.Reader) (int64, error) {
	f, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

func uploadBodyError(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "too_large", "message": fmt.Sprintf("upload exceeds %d MB; nothing was uploaded", MaxUploadBytes>>20)})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_upload", "message": "the upload body could not be read; nothing was uploaded"})
}

// printableName makes a rejected name safe to echo back and log.
func printableName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return '?'
		}
		return r
	}, s)
	return truncateRunes(s, 80)
}

// logUpload records file names, sizes and outcomes (never contents).
func (s *Server) logUpload(site fleet.Site, agentID string, pane fleet.Pane, cwd string, results []fleet.UploadResult) {
	ok := 0
	var names []string
	var attrs []map[string]any
	for _, r := range results {
		if r.Status == fleet.UploadOK {
			ok++
		}
		names = append(names, r.Name)
		a := map[string]any{"name": r.Name, "size": r.Size, "status": r.Status}
		if r.Error != "" {
			a["error"] = r.Error
		}
		attrs = append(attrs, a)
	}
	text := fmt.Sprintf("uploaded %d of %d files to %s: %s", ok, len(results), cwd, strings.Join(names, ", "))
	attrsAll := map[string]any{"cwd": cwd, "session": pane.SessionName, "files": attrs}
	if pane.CWDDeleted {
		text += " (the agent's working directory was deleted)"
		attrsAll["cwd_deleted"] = true
	}
	s.Log.Info("upload", "site", site.ID, "agent", agentID, "pane", pane.PaneID, "cwd", cwd, "cwd_deleted", pane.CWDDeleted, "uploaded", ok, "files", len(results))
	s.RecordEvents([]event.Event{{SiteID: site.ID, AgentID: agentID, PaneID: pane.PaneID, Kind: event.EventUpload, Source: "ui", Actor: "human", Text: truncateRunes(text, 2000),
		Attrs: attrsAll}})
}

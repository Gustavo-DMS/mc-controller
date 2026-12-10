package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Gustavo-DMS/mc-controller/internal/servers"
)

// Maps: render CronJobs write each server's BlueMap webapp and tiles to
// <MapsDir>/<name>/ (servers/maps.go); this serves them at /map/<name>/.
//
// Anyone logged in to the portal may open any map: owners share the link with
// the people they play with. The map pages never touch the Kubernetes API, so
// a map view (hundreds of tile requests) costs nothing there.

// The BlueMap webapp (Vue + three.js) sets inline styles and loads textures
// and workers from blob: URLs.
const mapCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; worker-src 'self' blob:; connect-src 'self' blob: data:; frame-ancestors 'none'; base-uri 'self'; form-action 'none'"

// Same rule as servers.nameRe; checked here so a path can't climb out of MapsDir.
var mapNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,18}[a-z0-9]$`)

type mapInfo struct {
	Enabled bool
	// Unsupported: the world is too old for BlueMap. TooOld is the version
	// to show ("" when only the world's own DataVersion said so).
	Unsupported bool
	TooOld      string
	MinVersion  string
	Ready       bool      // there's something to look at
	Rendered    time.Time // last successful render
	State       servers.MapState
}

func (a *App) mapDir(name string) string { return filepath.Join(a.cfg.MapsDir, name) }

func (a *App) mapInfo(ctx context.Context, s servers.Server) mapInfo {
	name := s.Name
	mi := mapInfo{Enabled: a.mgr.MapsEnabled(), MinVersion: servers.MapMinVersion}
	if !mi.Enabled {
		return mi
	}
	if !s.Mappable() {
		mi.Unsupported, mi.TooOld = true, s.MinecraftVersion
		return mi
	}
	// The render script found the world older than BlueMap supports.
	if _, err := os.Stat(filepath.Join(a.mapDir(name), ".unsupported")); err == nil {
		mi.Unsupported = true
		return mi
	}
	if _, err := os.Stat(filepath.Join(a.mapDir(name), "index.html")); err == nil {
		mi.Ready = true
	}
	if st, err := os.Stat(filepath.Join(a.mapDir(name), ".rendered")); err == nil {
		mi.Rendered = st.ModTime()
	}
	var err error
	if mi.State, err = a.mgr.MapState(ctx, name); err != nil {
		a.log.Warn("map state", "server", name, "err", err)
	}
	return mi
}

// mapCard is the map section of the server page (polled while rendering).
func (a *App) mapCard(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	a.render(w, "detail", "map", pageData{Server: s, Map: a.mapInfo(r.Context(), s)})
}

func (a *App) renderMap(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	err := a.mgr.RenderMap(r.Context(), s.Name)
	var ve *servers.ValidationError
	if err != nil && !errors.Is(err, servers.ErrRendering) && !errors.As(err, &ve) {
		a.fail(w, r, err)
		return
	}
	if err == nil {
		a.log.Info("map render started", "user", userFrom(r).Name, "server", s.Name)
	}
	a.mapCard(w, r)
}

// deleteMapFiles removes a deleted server's map, so a new server with the
// same name doesn't show the old world. Best effort, in the background: a
// big map is many small files.
func (a *App) deleteMapFiles(name string) {
	if !a.mgr.MapsEnabled() || !mapNameRe.MatchString(name) {
		return
	}
	go func() {
		for _, dir := range []string{a.mapDir(name), filepath.Join(a.cfg.MapsDir, ".data", name)} {
			if err := os.RemoveAll(dir); err != nil {
				a.log.Warn("delete map files", "server", name, "dir", dir, "err", err)
			}
		}
	}()
}

func (a *App) mapRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/map/"+r.PathValue("name")+"/", http.StatusMovedPermanently)
}

// mapFile serves one file of a map, the way BlueMap's own web server would
// (see its "external webserver" docs): tiles and textures.json are stored
// gzipped and must be sent with Content-Encoding: gzip, and a tile nobody has
// rendered is an empty 204, not a 404.
func (a *App) mapFile(w http.ResponseWriter, r *http.Request) {
	name, p := r.PathValue("name"), r.PathValue("path")
	if !a.mgr.MapsEnabled() || !mapNameRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	if p == "" || strings.HasSuffix(p, "/") {
		p += "index.html"
	}
	// Only the webapp and the map data: no dotfiles (.rendered), no sql.php.
	if !fs.ValidPath(p) || strings.HasPrefix(p, ".") || strings.Contains(p, "/.") || strings.HasSuffix(p, ".php") {
		http.NotFound(w, r)
		return
	}
	root := os.DirFS(a.mapDir(name))

	switch {
	case p == "index.html" || strings.HasSuffix(p, ".json"):
		// settings.json, live markers and the page change with each render.
		w.Header().Set("Cache-Control", "no-cache")
	default:
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}

	if f, err := root.Open(p); err == nil {
		defer f.Close()
		if st, err := f.Stat(); err == nil && !st.IsDir() {
			http.ServeContent(w, r, path.Base(p), st.ModTime(), f.(io.ReadSeeker))
			return
		}
	}
	if b, err := fs.ReadFile(root, p+".gz"); err == nil {
		h := w.Header()
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		ct := mime.TypeByExtension(path.Ext(p))
		if ct == "" {
			ct = "application/octet-stream"
		}
		h.Set("Content-Type", ct)
		// ServeContent would answer Range requests with slices of the
		// gzip stream; tiles are small, send them whole.
		_, _ = io.Copy(w, bytes.NewReader(b))
		return
	}
	if strings.Contains(p, "/tiles/") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.NotFound(w, r)
}

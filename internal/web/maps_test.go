package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Gustavo-DMS/mc-controller/internal/config"
)

func newMapsApp(t *testing.T) (http.Handler, string, func() []batchv1.Job) {
	t.Helper()
	dir := t.TempDir()
	h, kc := newTestAppWith(t, func(c *config.Config) {
		c.MapsClaim, c.MapsDir, c.MapImage = "bluemap", dir, "bluemap:test"
	})
	jobs := func() []batchv1.Job {
		l, err := kc.BatchV1().Jobs(ns).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return l.Items
	}
	return h, dir, jobs
}

func write(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func gz(t *testing.T, s string) []byte {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write([]byte(s))
	_ = zw.Close()
	return b.Bytes()
}

func TestMapFiles(t *testing.T) {
	h, dir, _ := newMapsApp(t)
	m := filepath.Join(dir, "survival")
	write(t, filepath.Join(m, "index.html"), []byte("<html>bluemap</html>"))
	write(t, filepath.Join(m, ".rendered"), nil)
	write(t, filepath.Join(m, "sql.php"), []byte("<?php"))
	write(t, filepath.Join(m, "maps/overworld/tiles/0/x0/z0.prbm.gz"), gz(t, "tile"))
	write(t, filepath.Join(m, "maps/overworld/textures.json.gz"), gz(t, "{}"))
	get := func(p string) *httptest.ResponseRecorder { return do(t, h, req{method: "GET", path: p, user: "bob"}) }

	if w := get("/map/survival"); w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != "/map/survival/" {
		t.Errorf("redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
	w := get("/map/survival/")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "bluemap") {
		t.Errorf("index: %d", w.Code)
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "'unsafe-inline'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("map CSP: %q", csp)
	}
	w = get("/map/survival/maps/overworld/tiles/0/x0/z0.prbm")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || !bytes.Equal(w.Body.Bytes(), gz(t, "tile")) {
		t.Errorf("gzipped tile: %d %q", w.Code, w.Header().Get("Content-Encoding"))
	}
	if w = get("/map/survival/maps/overworld/textures.json"); w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("textures.json: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w = get("/map/survival/maps/overworld/tiles/1/x9/z9.png"); w.Code != http.StatusNoContent {
		t.Errorf("missing tile: want 204, got %d", w.Code)
	}
	for _, p := range []string{"/map/survival/.rendered", "/map/survival/sql.php", "/map/survival/nope.js", "/map/survival/../survival/index.html", "/map/..%2f..%2fetc/passwd", "/map/Bad_Name/index.html"} {
		if w = get(p); w.Code == 200 {
			t.Errorf("%s: served (%d)", p, w.Code)
		}
	}
	if w = do(t, h, req{method: "GET", path: "/map/survival/"}); w.Code != http.StatusUnauthorized {
		t.Errorf("map without login: %d", w.Code)
	}
}

func TestMapCardRenderAndDelete(t *testing.T) {
	h, dir, jobs := newMapsApp(t)
	if w := do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("survival"), htmx: true}); w.Header().Get("HX-Redirect") == "" {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	w := do(t, h, req{method: "GET", path: "/s/survival", user: "alice"})
	if !strings.Contains(w.Body.String(), "No map yet") || !strings.Contains(w.Body.String(), "Render now") {
		t.Errorf("map card missing")
	}

	if w = do(t, h, req{method: "POST", path: "/s/survival/map", user: "bob", htmx: true}); w.Code != http.StatusNotFound {
		t.Errorf("render by non-owner: %d", w.Code)
	}
	w = do(t, h, req{method: "POST", path: "/s/survival/map", user: "alice", htmx: true})
	if w.Code != 200 || len(jobs()) != 1 {
		t.Fatalf("render now: %d, %d jobs", w.Code, len(jobs()))
	}
	if !strings.Contains(w.Body.String(), "Rendering now") || !strings.Contains(w.Body.String(), `hx-trigger="every 10s"`) {
		t.Errorf("card doesn't show the render: %s", w.Body)
	}
	env := map[string]string{}
	for _, e := range jobs()[0].Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["SERVER"] != "survival" || env["RENDER_ALWAYS"] != "1" {
		t.Errorf("job env: %v", env)
	}
	do(t, h, req{method: "POST", path: "/s/survival/map", user: "alice", htmx: true})
	if n := len(jobs()); n != 1 {
		t.Errorf("second render while one runs: %d jobs", n)
	}

	write(t, filepath.Join(dir, "survival", "index.html"), []byte("x"))
	write(t, filepath.Join(dir, ".data", "survival", "lock"), nil)
	do(t, h, req{method: "DELETE", path: "/s/survival", user: "alice", htmx: true})
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, e1 := os.Stat(filepath.Join(dir, "survival"))
		_, e2 := os.Stat(filepath.Join(dir, ".data", "survival"))
		if os.IsNotExist(e1) && os.IsNotExist(e2) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("map files not deleted")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNoMapCardWhenDisabled(t *testing.T) {
	h, _ := newTestApp(t)
	do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("survival"), htmx: true})
	if w := do(t, h, req{method: "GET", path: "/s/survival", user: "alice"}); strings.Contains(w.Body.String(), "Render now") {
		t.Errorf("map card shown with maps off")
	}
	if w := do(t, h, req{method: "GET", path: "/map/survival/", user: "alice"}); w.Code != http.StatusNotFound {
		t.Errorf("maps off: %d", w.Code)
	}
}

func TestMapCardOldVersion(t *testing.T) {
	h, dir, jobs := newMapsApp(t)
	f := vanilla("retro")
	f.Set("version", "1.12.2")
	if w := do(t, h, req{method: "POST", path: "/servers", user: "alice", form: f, htmx: true}); w.Header().Get("HX-Redirect") == "" {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	body := do(t, h, req{method: "GET", path: "/s/retro", user: "alice"}).Body.String()
	if !strings.Contains(body, "Maps need Minecraft 1.13.2 or newer, and this server runs 1.12.2") || strings.Contains(body, "Render now") {
		t.Errorf("old-version card wrong")
	}
	if w := do(t, h, req{method: "POST", path: "/s/retro/map", user: "alice", htmx: true}); w.Code != 200 || len(jobs()) != 0 {
		t.Errorf("render of old world: %d, %d jobs", w.Code, len(jobs()))
	}

	// Version unknown, but the render script found the world too old.
	do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("mystery"), htmx: true})
	write(t, filepath.Join(dir, "mystery", ".unsupported"), []byte("1343\n"))
	body = do(t, h, req{method: "GET", path: "/s/mystery", user: "alice"}).Body.String()
	if !strings.Contains(body, "this world is older") || strings.Contains(body, "Render now") {
		t.Errorf("marker card wrong")
	}
}

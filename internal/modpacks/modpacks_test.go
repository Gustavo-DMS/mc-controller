package modpacks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func fakeAPI(t *testing.T) *Resolver {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/project/cobblemon/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"version_type":"beta","game_versions":["1.21.4"]},
			{"version_type":"release","game_versions":["1.20.1","1.20"]}
		]`))
	})
	mux.HandleFunc("GET /v2/project/cobblemon/version/abc123", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version_type":"release","game_versions":["1.19.2"]}`))
	})
	mux.HandleFunc("GET /v1/mods/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("slug") != "skyfactory-4" || r.URL.Query().Get("classId") != "4471" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":296062,"mainFileId":2,
			"latestFiles":[{"id":1,"gameVersions":["1.16.5"]},{"id":2,"gameVersions":["Forge","1.12.2","Server"]}],
			"latestFilesIndexes":[{"gameVersion":"1.12.2"}]}]}`))
	})
	mux.HandleFunc("GET /v1/mods/296062/files/77", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"gameVersions":["1.12","Forge"]}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r := New("key")
	r.ModrinthAPI, r.CurseAPI = srv.URL, srv.URL
	return r
}

func TestModrinth(t *testing.T) {
	r := fakeAPI(t)
	ctx := context.Background()
	for ref, want := range map[string]string{
		"cobblemon":                              "1.20.1", // newest release, not the beta
		"https://modrinth.com/modpack/cobblemon": "1.20.1",
		"https://modrinth.com/modpack/cobblemon/version/abc123": "1.19.2",
	} {
		if got, err := r.Modrinth(ctx, ref); err != nil || got != want {
			t.Errorf("%s: got %q %v, want %s", ref, got, err, want)
		}
	}
	if _, err := r.Modrinth(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if _, err := r.Modrinth(ctx, "../etc"); err == nil {
		t.Errorf("path traversal accepted")
	}
}

func TestCurseForge(t *testing.T) {
	r := fakeAPI(t)
	ctx := context.Background()
	got, err := r.CurseForge(ctx, "https://www.curseforge.com/minecraft/modpacks/skyfactory-4")
	if err != nil || got != "1.12.2" {
		t.Errorf("main file: %q %v", got, err)
	}
	got, err = r.CurseForge(ctx, "https://www.curseforge.com/minecraft/modpacks/skyfactory-4/files/77")
	if err != nil || got != "1.12" {
		t.Errorf("pinned file: %q %v", got, err)
	}
	if _, err := r.CurseForge(ctx, "https://www.curseforge.com/minecraft/modpacks/nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown pack: %v", err)
	}
	r.CFKey = ""
	if _, err := r.CurseForge(ctx, "https://www.curseforge.com/minecraft/modpacks/skyfactory-4"); !errors.Is(err, ErrNoKey) {
		t.Errorf("no key: %v", err)
	}
}

func TestNewest(t *testing.T) {
	if v, _ := newest([]string{"1.9", "Fabric", "1.10.2", "1.10"}); v != "1.10.2" {
		t.Errorf("got %s", v)
	}
	if _, err := newest([]string{"Forge"}); err == nil {
		t.Errorf("want an error")
	}
}

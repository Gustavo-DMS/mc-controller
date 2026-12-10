package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Gustavo-DMS/mc-controller/internal/config"
	"github.com/Gustavo-DMS/mc-controller/internal/servers"
)

const ns = "minecraft"

// fakePacks knows two modpacks; everything else fails, as when the API is down.
type fakePacks struct{}

func (fakePacks) Modrinth(_ context.Context, ref string) (string, error) {
	if ref == "old-pack" {
		return "1.12.2", nil
	}
	return "", errors.New("down")
}

func (fakePacks) CurseForge(_ context.Context, u string) (string, error) {
	if u == "https://www.curseforge.com/minecraft/modpacks/skyfactory-4" {
		return "1.12.2", nil
	}
	return "", errors.New("down")
}

func newTestApp(t *testing.T) (http.Handler, *fake.Clientset) {
	t.Helper()
	return newTestAppWith(t, nil)
}

func newTestAppWith(t *testing.T, mod func(*config.Config)) (http.Handler, *fake.Clientset) {
	t.Helper()
	kc := fake.NewClientset()
	// The fake tracker has no scale subresource: apply it to the StatefulSet by hand.
	kc.PrependReactor("update", "statefulsets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "scale" {
			return false, nil, nil
		}
		sc := a.(k8stesting.UpdateAction).GetObject().(*autoscalingv1.Scale)
		sts, err := kc.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("statefulsets"), ns, sc.Name)
		if err != nil {
			return true, nil, err
		}
		s := sts.(*appsv1.StatefulSet).DeepCopy()
		s.Spec.Replicas = &sc.Spec.Replicas
		return true, sc, kc.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("statefulsets"), s, ns)
	})
	cfg := config.Config{
		Namespace: ns, Domain: "mc.example.com", AdminGroup: "admins",
		MaxServersPerUser: 2, MaxMemoryGiB: 8, StorageClass: "local-path",
		StorageSize: resource.MustParse("10Gi"), QuotaName: "minecraft", CFSecret: "minecraft",
		SleepAfter: 12 * time.Hour,
	}
	if mod != nil {
		mod(&cfg)
	}
	mgr := servers.NewManager(kc, ns, servers.Options{
		Domain: cfg.Domain, StorageClass: cfg.StorageClass, StorageSize: cfg.StorageSize, CFSecret: cfg.CFSecret,
		MapsClaim: cfg.MapsClaim, MapImage: cfg.MapImage,
	})
	app, err := New(cfg, mgr, fakePacks{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return app.Handler(), kc
}

type req struct {
	method, path, user, groups string
	form                       url.Values
	htmx                       bool
}

func do(t *testing.T, h http.Handler, r req) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if r.form != nil {
		body = strings.NewReader(r.form.Encode())
	}
	hr := httptest.NewRequest(r.method, r.path, body)
	if r.form != nil {
		hr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if r.user != "" {
		hr.Header.Set("Remote-User", r.user)
		hr.Header.Set("Remote-Groups", r.groups)
	}
	if r.htmx {
		hr.Header.Set("HX-Request", "true")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, hr)
	return w
}

func vanilla(name string) url.Values {
	return url.Values{"name": {name}, "type": {"VANILLA"}, "version": {"LATEST"}, "memory": {"2"}, "java": {"21"}}
}

func TestAuthAndCSRF(t *testing.T) {
	h, _ := newTestApp(t)
	if w := do(t, h, req{method: "GET", path: "/"}); w.Code != http.StatusUnauthorized {
		t.Errorf("no Remote-User: got %d", w.Code)
	}
	if w := do(t, h, req{method: "GET", path: "/healthz"}); w.Code != http.StatusOK {
		t.Errorf("healthz must not need auth: got %d", w.Code)
	}
	if w := do(t, h, req{method: "GET", path: "/static/htmx.min.js"}); w.Code != http.StatusOK {
		t.Errorf("static: got %d", w.Code)
	}
	if w := do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("abc")}); w.Code != http.StatusForbidden {
		t.Errorf("POST without HX-Request: got %d", w.Code)
	}
	w := do(t, h, req{method: "GET", path: "/", user: "alice"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "New server") {
		t.Errorf("index: %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "nobody online for 12 hours") {
		t.Errorf("sleep period not shown")
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("CSP missing: %q", csp)
	}
}

func TestCreateListAndOwnership(t *testing.T) {
	h, kc := newTestApp(t)
	ctx := context.Background()

	w := do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("survival"), htmx: true})
	if w.Header().Get("HX-Redirect") != "/s/survival" {
		t.Fatalf("create: %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
	sts, err := kc.AppsV1().StatefulSets(ns).Get(ctx, "survival", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sts.Annotations["minecraft.gustavodms.com.br/owner"] != "alice" {
		t.Errorf("owner not recorded")
	}
	if *sts.Spec.Replicas != 1 {
		t.Errorf("a new server starts right away, replicas = %d", *sts.Spec.Replicas)
	}

	// Same name again: refused with a message, not a crash.
	w = do(t, h, req{method: "POST", path: "/servers", user: "bob", form: vanilla("survival"), htmx: true})
	if w.Header().Get("HX-Retarget") != "#flash" || !strings.Contains(w.Body.String(), "taken") {
		t.Errorf("duplicate name: %q", w.Body.String())
	}
	// Invalid input.
	w = do(t, h, req{method: "POST", path: "/servers", user: "bob", form: vanilla("X"), htmx: true})
	if !strings.Contains(w.Body.String(), "Name:") {
		t.Errorf("invalid name: %q", w.Body.String())
	}

	// Bob doesn't see or touch Alice's server.
	if w := do(t, h, req{method: "GET", path: "/servers", user: "bob"}); strings.Contains(w.Body.String(), "survival") {
		t.Errorf("bob sees alice's server")
	}
	for _, r := range []req{
		{method: "GET", path: "/s/survival", user: "bob"},
		{method: "POST", path: "/s/survival/stop", user: "bob", htmx: true},
		{method: "DELETE", path: "/s/survival", user: "bob", htmx: true},
		{method: "POST", path: "/s/survival/console", user: "bob", htmx: true, form: url.Values{"command": {"op bob"}}},
	} {
		if w := do(t, h, r); w.Code != http.StatusNotFound {
			t.Errorf("bob %s %s: got %d, want 404", r.method, r.path, w.Code)
		}
	}
	// An admin does.
	if w := do(t, h, req{method: "GET", path: "/servers", user: "root", groups: "devs,admins"}); !strings.Contains(w.Body.String(), "survival") {
		t.Errorf("admin doesn't see alice's server")
	}

	// Alice stops it.
	w = do(t, h, req{method: "POST", path: "/s/survival/stop", user: "alice", htmx: true})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Sleeping") {
		t.Errorf("stop: %d %s", w.Code, w.Body.String())
	}
}

func TestPerUserLimit(t *testing.T) {
	h, _ := newTestApp(t)
	for _, n := range []string{"one", "two"} {
		do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla(n), htmx: true})
	}
	w := do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("three"), htmx: true})
	if !strings.Contains(w.Body.String(), "most allowed") {
		t.Errorf("limit not enforced: %q", w.Body.String())
	}
	// Admins aren't limited.
	w = do(t, h, req{method: "POST", path: "/servers", user: "root", groups: "admins", form: vanilla("three"), htmx: true})
	if w.Header().Get("HX-Redirect") == "" {
		t.Errorf("admin limited: %q", w.Body.String())
	}
}

func TestDeleteRemovesWorldAndBlocksStaleName(t *testing.T) {
	h, kc := newTestApp(t)
	ctx := context.Background()
	do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("world"), htmx: true})
	// The StatefulSet controller would create this; the fake doesn't.
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: servers.PVCName("world"), Namespace: ns}}
	if _, err := kc.CoreV1().PersistentVolumeClaims(ns).Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	w := do(t, h, req{method: "DELETE", path: "/s/world", user: "alice", htmx: true})
	if w.Header().Get("HX-Redirect") != "/" {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if _, err := kc.CoreV1().PersistentVolumeClaims(ns).Get(ctx, servers.PVCName("world"), metav1.GetOptions{}); err == nil {
		t.Errorf("world PVC not deleted")
	}
	if _, err := kc.CoreV1().Services(ns).Get(ctx, "world", metav1.GetOptions{}); err == nil {
		t.Errorf("service not deleted")
	}

	// A leftover world under a name must not be handed to a new server.
	if _, err := kc.CoreV1().PersistentVolumeClaims(ns).Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	w = do(t, h, req{method: "POST", path: "/servers", user: "bob", form: vanilla("world"), htmx: true})
	if !strings.Contains(w.Body.String(), "old world") {
		t.Errorf("stale PVC reused: %q", w.Body.String())
	}
}

func TestLogsWhenAsleep(t *testing.T) {
	h, _ := newTestApp(t)
	do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("quiet"), htmx: true})
	w := do(t, h, req{method: "GET", path: "/s/quiet/logs", user: "alice"})
	if !strings.Contains(w.Body.String(), "event: asleep") || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Errorf("logs: %q", w.Body.String())
	}
}

func TestMods(t *testing.T) {
	h, kc := newTestApp(t)
	ctx := context.Background()
	modsEnv := func(name string) (string, bool) {
		sts, err := kc.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
			if e.Name == "MODRINTH_PROJECTS" {
				return e.Value, true
			}
		}
		return "", false
	}

	form := url.Values{"name": {"modded"}, "type": {"FABRIC"}, "version": {"LATEST"}, "memory": {"3"}, "java": {"25"}, "mods": {"fabric-api\nlithium"}}
	if w := do(t, h, req{method: "POST", path: "/servers", user: "alice", form: form, htmx: true}); w.Header().Get("HX-Redirect") == "" {
		t.Fatalf("create: %s", w.Body.String())
	}
	if v, _ := modsEnv("modded"); v != "fabric-api,lithium" {
		t.Errorf("after create: %q", v)
	}
	if w := do(t, h, req{method: "GET", path: "/s/modded", user: "alice"}); !strings.Contains(w.Body.String(), "fabric-api\nlithium") {
		t.Errorf("detail page doesn't show the list")
	}

	w := do(t, h, req{method: "POST", path: "/s/modded/mods", user: "alice", htmx: true, form: url.Values{"mods": {"sodium, lithium"}}})
	if !strings.Contains(w.Body.String(), "Saved") {
		t.Errorf("set mods: %s", w.Body.String())
	}
	env := func() []corev1.EnvVar {
		sts, _ := kc.AppsV1().StatefulSets(ns).Get(ctx, "modded", metav1.GetOptions{})
		return sts.Spec.Template.Spec.Containers[0].Env
	}
	if v, _ := modsEnv("modded"); v != "sodium,lithium" {
		t.Errorf("after edit: %q", v)
	}
	if len(env()) < 6 {
		t.Errorf("patch dropped other env vars: %v", env())
	}

	w = do(t, h, req{method: "POST", path: "/s/modded/mods", user: "alice", htmx: true, form: url.Values{"mods": {"bad;name"}}})
	if !strings.Contains(w.Body.String(), "isn&#39;t a Modrinth project") {
		t.Errorf("invalid mods: %s", w.Body.String())
	}

	do(t, h, req{method: "POST", path: "/s/modded/mods", user: "alice", htmx: true, form: url.Values{"mods": {""}}})
	if _, has := modsEnv("modded"); has {
		t.Errorf("empty list should remove MODRINTH_PROJECTS")
	}

	if w := do(t, h, req{method: "POST", path: "/s/modded/mods", user: "bob", htmx: true, form: url.Values{"mods": {"x"}}}); w.Code != http.StatusNotFound {
		t.Errorf("bob edits alice's mods: %d", w.Code)
	}

	do(t, h, req{method: "POST", path: "/servers", user: "alice", form: vanilla("plain"), htmx: true})
	w = do(t, h, req{method: "POST", path: "/s/plain/mods", user: "alice", htmx: true, form: url.Values{"mods": {"lithium"}}})
	if !strings.Contains(w.Body.String(), "doesn&#39;t take mods") {
		t.Errorf("vanilla accepted mods: %s", w.Body.String())
	}
}

func image(t *testing.T, kc *fake.Clientset, name string) (string, string) {
	t.Helper()
	sts, err := kc.AppsV1().StatefulSets(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return sts.Spec.Template.Spec.Containers[0].Image, sts.Annotations["minecraft.gustavodms.com.br/java"]
}

func TestAutoJava(t *testing.T) {
	h, kc := newTestApp(t)
	cases := []struct {
		name string
		form url.Values
		want string
	}{
		{"latest", url.Values{"type": {"VANILLA"}, "version": {"LATEST"}}, "25"},
		{"forge", url.Values{"type": {"FORGE"}, "version": {"1.12.2"}}, "8"},
		{"paper", url.Values{"type": {"PAPER"}, "version": {"1.20.1"}}, "17"},
		{"sky", url.Values{"type": {"AUTO_CURSEFORGE"}, "modpack": {"https://www.curseforge.com/minecraft/modpacks/skyfactory-4"}}, "8"},
		{"oldpack", url.Values{"type": {"MODRINTH"}, "modpack": {"old-pack"}}, "8"},
		{"unknown", url.Values{"type": {"MODRINTH"}, "modpack": {"some-pack"}}, "21"}, // lookup failed: fallback
	}
	for _, c := range cases {
		c.form.Set("name", c.name)
		c.form.Set("memory", "2")
		c.form.Set("java", "auto")
		if w := do(t, h, req{method: "POST", path: "/servers", user: "root", groups: "admins", form: c.form, htmx: true}); w.Header().Get("HX-Redirect") == "" {
			t.Fatalf("%s: %s", c.name, w.Body.String())
		}
		img, ann := image(t, kc, c.name)
		if img != "itzg/minecraft-server:stable-java"+c.want || ann != c.want {
			t.Errorf("%s: image %s, annotation %s, want Java %s", c.name, img, ann, c.want)
		}
	}
}

func TestSetJava(t *testing.T) {
	h, kc := newTestApp(t)
	ctx := context.Background()
	form := url.Values{"name": {"sky"}, "type": {"AUTO_CURSEFORGE"}, "modpack": {"https://www.curseforge.com/minecraft/modpacks/skyfactory-4"}, "memory": {"8"}, "java": {"25"}}
	do(t, h, req{method: "POST", path: "/servers", user: "alice", form: form, htmx: true})
	// A crash-looping pod: never ready.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sky-0", Namespace: ns, Labels: map[string]string{
		"app.kubernetes.io/managed-by": "mc-controller", "minecraft.gustavodms.com.br/server": "sky"}}}
	if _, err := kc.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	w := do(t, h, req{method: "POST", path: "/s/sky/java", user: "alice", htmx: true, form: url.Values{"java": {"8"}}})
	if !strings.Contains(w.Body.String(), "Saved: Java 8") {
		t.Errorf("set java: %s", w.Body.String())
	}
	if img, ann := image(t, kc, "sky"); img != "itzg/minecraft-server:stable-java8" || ann != "8" {
		t.Errorf("after set: %s %s", img, ann)
	}
	if _, err := kc.CoreV1().Pods(ns).Get(ctx, "sky-0", metav1.GetOptions{}); err == nil {
		t.Errorf("stuck pod should be deleted so it restarts on the new image")
	}
	sts, _ := kc.AppsV1().StatefulSets(ns).Get(ctx, "sky", metav1.GetOptions{})
	if len(sts.Spec.Template.Spec.Containers[0].Env) < 6 {
		t.Errorf("patch dropped env vars")
	}

	do(t, h, req{method: "POST", path: "/s/sky/java", user: "alice", htmx: true, form: url.Values{"java": {"21"}}})
	w = do(t, h, req{method: "POST", path: "/s/sky/java", user: "alice", htmx: true, form: url.Values{"java": {"auto"}}})
	if img, _ := image(t, kc, "sky"); img != "itzg/minecraft-server:stable-java8" || !strings.Contains(w.Body.String(), "Java 8") {
		t.Errorf("auto on the server page: %s %s", img, w.Body.String())
	}

	if w := do(t, h, req{method: "POST", path: "/s/sky/java", user: "alice", htmx: true, form: url.Values{"java": {"7"}}}); !strings.Contains(w.Body.String(), "Unknown Java") {
		t.Errorf("bad java: %s", w.Body.String())
	}
	if w := do(t, h, req{method: "POST", path: "/s/sky/java", user: "bob", htmx: true, form: url.Values{"java": {"8"}}}); w.Code != http.StatusNotFound {
		t.Errorf("bob changes alice's java: %d", w.Code)
	}
	if w := do(t, h, req{method: "GET", path: "/s/sky", user: "alice"}); !strings.Contains(w.Body.String(), `<option value="8" selected>`) {
		t.Errorf("detail page doesn't select the current Java")
	}
}

func TestProperties(t *testing.T) {
	h, kc := newTestApp(t)
	ctx := context.Background()
	propsEnv := func() (string, bool) {
		sts, _ := kc.AppsV1().StatefulSets(ns).Get(ctx, "props", metav1.GetOptions{})
		for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
			if e.Name == "CUSTOM_SERVER_PROPERTIES" {
				return e.Value, true
			}
		}
		return "", false
	}
	form := vanilla("props")
	form.Set("properties", "pvp=false\ndifficulty=hard")
	do(t, h, req{method: "POST", path: "/servers", user: "alice", form: form, htmx: true})
	if v, _ := propsEnv(); v != "pvp=false\ndifficulty=hard" {
		t.Errorf("after create: %q", v)
	}
	if w := do(t, h, req{method: "GET", path: "/s/props", user: "alice"}); !strings.Contains(w.Body.String(), "pvp=false\ndifficulty=hard") {
		t.Errorf("detail page doesn't show the properties")
	}

	w := do(t, h, req{method: "POST", path: "/s/props/properties", user: "alice", htmx: true, form: url.Values{"properties": {"view-distance=12"}}})
	if !strings.Contains(w.Body.String(), "Saved") {
		t.Errorf("set: %s", w.Body.String())
	}
	if v, _ := propsEnv(); v != "view-distance=12" {
		t.Errorf("after edit: %q", v)
	}
	w = do(t, h, req{method: "POST", path: "/s/props/properties", user: "alice", htmx: true, form: url.Values{"properties": {"rcon.port=1"}}})
	if !strings.Contains(w.Body.String(), "can&#39;t be changed") {
		t.Errorf("blocked property accepted: %s", w.Body.String())
	}
	do(t, h, req{method: "POST", path: "/s/props/properties", user: "alice", htmx: true, form: url.Values{"properties": {""}}})
	if _, has := propsEnv(); has {
		t.Errorf("empty list should remove the env var")
	}

	form = vanilla("badprops")
	form.Set("properties", "server-port=1")
	if w := do(t, h, req{method: "POST", path: "/servers", user: "alice", form: form, htmx: true}); !strings.Contains(w.Body.String(), "server-port") {
		t.Errorf("create with blocked property: %s", w.Body.String())
	}
}

package servers

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func mapOpts() Options {
	o := testOpts
	o.MapsClaim, o.MapImage, o.MapTimeZone = "bluemap", "bluemap:test", "America/Sao_Paulo"
	return o
}

func TestBuildMapCronJob(t *testing.T) {
	r := &Request{Name: "survival", Owner: "alice", Type: Vanilla, Version: "1.21.4", MemoryGiB: 3, Java: "21"}
	sts := BuildStatefulSet(r, testOpts)
	sts.UID = types.UID("uid-1")
	cj := BuildMapCronJob(sts, mapOpts())

	if cj.Name != "survival-map" || cj.OwnerReferences[0].UID != "uid-1" || cj.OwnerReferences[0].Kind != "StatefulSet" {
		t.Errorf("name/owner: %s %+v", cj.Name, cj.OwnerReferences)
	}
	pod := cj.Spec.JobTemplate.Spec.Template
	// The server list finds server pods by managed-by; a render pod must not look like one.
	if _, ok := pod.Labels[labelManagedBy]; ok {
		t.Errorf("render pod carries %s", labelManagedBy)
	}
	vols := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			vols[v.Name] = v.PersistentVolumeClaim.ClaimName
			if v.Name == "world" && !v.PersistentVolumeClaim.ReadOnly {
				t.Errorf("world must be mounted read-only")
			}
		}
	}
	if vols["world"] != "data-survival-0" || vols["maps"] != "bluemap" {
		t.Errorf("volumes: %v", vols)
	}
	c := pod.Spec.Containers[0]
	if c.Image != "bluemap:test" || !strings.Contains(c.Command[2], "cli.jar") {
		t.Errorf("container: %s %v", c.Image, c.Command[:2])
	}
	if env := envMap(c); env["SERVER"] != "survival" || env["MC_VERSION"] != "1.21.4" {
		t.Errorf("env: %v", env)
	}
	if *cj.Spec.TimeZone != "America/Sao_Paulo" {
		t.Errorf("time zone")
	}
}

func TestMapVersionAndSchedule(t *testing.T) {
	for _, tc := range []struct {
		ann  map[string]string
		want string
	}{
		{map[string]string{annVersion: "LATEST"}, ""},
		{map[string]string{annVersion: "26.2"}, "26.2"},
		{map[string]string{annVersion: "", annMinecraft: "1.21.1"}, "1.21.1"},
	} {
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Annotations: tc.ann}}
		if got := mapMinecraftVersion(sts); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.ann, got, tc.want)
		}
	}
	for _, n := range []string{"atm", "mqga", "skyfds", "survival", "a-very-long-name-xx"} {
		var min, hour int
		var rest string
		if _, err := fmt.Sscanf(mapSchedule(n), "%d %d %s", &min, &hour, &rest); err != nil || min > 59 || hour < 3 || hour > 5 {
			t.Errorf("%s: schedule %q", n, mapSchedule(n))
		}
	}
}

func TestModpackVersionKept(t *testing.T) {
	r := &Request{Name: "atm", Type: CurseForge, Modpack: "x", Java: JavaAuto}
	r.PickJava("1.21.1")
	if a := annotations(r); a[annMinecraft] != "1.21.1" {
		t.Errorf("annotation: %q", a[annMinecraft])
	}
}

func TestSyncMaps(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewClientset()
	m := NewManager(kc, "minecraft", mapOpts())
	for _, n := range []string{"one", "two"} {
		if err := m.Create(ctx, &Request{Name: n, Owner: "alice", Type: Vanilla, Version: "1.21.4", MemoryGiB: 2, Java: "21"}); err != nil {
			t.Fatal(err)
		}
	}
	// "one" predates maps; "two" has an old image.
	_ = kc.BatchV1().CronJobs("minecraft").Delete(ctx, "one-map", metav1.DeleteOptions{})
	cj, _ := kc.BatchV1().CronJobs("minecraft").Get(ctx, "two-map", metav1.GetOptions{})
	cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image = "bluemap:old"
	_, _ = kc.BatchV1().CronJobs("minecraft").Update(ctx, cj, metav1.UpdateOptions{})

	if err := m.SyncMaps(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"one-map", "two-map"} {
		cj, err := kc.BatchV1().CronJobs("minecraft").Get(ctx, n, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		if img := cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image; img != "bluemap:test" {
			t.Errorf("%s image %s", n, img)
		}
	}
}

func TestNoMapsWhenDisabled(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewClientset()
	m := NewManager(kc, "minecraft", testOpts)
	if err := m.Create(ctx, &Request{Name: "one", Owner: "alice", Type: Vanilla, Version: "1.21.4", MemoryGiB: 2, Java: "21"}); err != nil {
		t.Fatal(err)
	}
	if l, _ := kc.BatchV1().CronJobs("minecraft").List(ctx, metav1.ListOptions{}); len(l.Items) != 0 {
		t.Errorf("cronjob created with maps off")
	}
}

func TestMapSupported(t *testing.T) {
	for v, want := range map[string]bool{
		"": true, "LATEST": true, "SNAPSHOT": true, "26.2": true, "1.21.1": true,
		"1.13.2": true, "1.13.1": false, "1.13": false, "1.12.2": false, "1.7.10": false,
		"1.20.5-pre1": true, "weird": true,
	} {
		if got := MapSupported(v); got != want {
			t.Errorf("%q: %v, want %v", v, got, want)
		}
	}
}

func TestSyncMapsSkipsOldWorlds(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewClientset()
	m := NewManager(kc, "minecraft", mapOpts())
	mk := func(r *Request) {
		t.Helper()
		if err := m.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// Created with maps on, before the version was known: has a CronJob.
	mk(&Request{Name: "sky", Owner: "a", Type: CurseForge, Modpack: "https://www.curseforge.com/minecraft/modpacks/skyfactory-4", MemoryGiB: 6, Java: "8"})
	mk(&Request{Name: "atm", Owner: "a", Type: CurseForge, Modpack: "https://www.curseforge.com/minecraft/modpacks/all-the-mods-10", MemoryGiB: 8, Java: "21"})
	mk(&Request{Name: "old", Owner: "a", Type: Vanilla, Version: "1.12.2", MemoryGiB: 2, Java: "8"})
	cjs := func() map[string]bool {
		l, _ := kc.BatchV1().CronJobs("minecraft").List(ctx, metav1.ListOptions{})
		out := map[string]bool{}
		for _, c := range l.Items {
			out[c.Name] = true
		}
		return out
	}
	if got := cjs(); !got["sky-map"] || !got["atm-map"] || got["old-map"] {
		t.Fatalf("before sync: %v", got)
	}

	lookup := func(_ context.Context, ty Type, pack string) (string, error) {
		if strings.Contains(pack, "skyfactory") {
			return "1.12.2", nil
		}
		return "1.21.1", nil
	}
	if err := m.SyncMaps(ctx, lookup); err != nil {
		t.Fatal(err)
	}
	if got := cjs(); got["sky-map"] || !got["atm-map"] {
		t.Errorf("after sync: %v", got)
	}
	s, _ := m.Get(ctx, "sky")
	if s.MinecraftVersion != "1.12.2" || s.Mappable() {
		t.Errorf("sky: version %q, mappable %v", s.MinecraftVersion, s.Mappable())
	}
	if err := m.RenderMap(ctx, "sky"); err == nil || !strings.Contains(err.Error(), "1.13.2") {
		t.Errorf("render of an old world: %v", err)
	}
	if l, _ := kc.BatchV1().Jobs("minecraft").List(ctx, metav1.ListOptions{}); len(l.Items) != 0 {
		t.Errorf("job created for an old world")
	}
}

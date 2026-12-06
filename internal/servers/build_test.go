package servers

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

var testOpts = Options{Domain: "mc.example.com", StorageClass: "local-path", StorageSize: resource.MustParse("10Gi"), CFSecret: "minecraft"}

func envMap(c corev1.Container) map[string]string {
	m := map[string]string{}
	for _, e := range c.Env {
		m[e.Name] = e.Value
	}
	return m
}

func TestBuildMatchesMCRouterContract(t *testing.T) {
	r := &Request{Name: "survival", Owner: "alice@example", Type: Vanilla, Version: "1.21.4", MemoryGiB: 3, Java: "21"}
	svc := BuildService(r, testOpts)
	sts := BuildStatefulSet(r, testOpts)

	if svc.Name != sts.Name || sts.Spec.ServiceName != sts.Name {
		t.Fatalf("mc-router needs Service name == StatefulSet name == serviceName")
	}
	if got := svc.Annotations[annRouterHost]; got != "survival.mc.example.com" {
		t.Errorf("externalServerName = %q", got)
	}
	if svc.Spec.Ports[0].Name != "minecraft" {
		t.Errorf("mc-router picks the port named minecraft")
	}
	if *sts.Spec.Replicas != 0 {
		t.Errorf("servers must be created asleep")
	}
	if svc.Annotations[annOwner] != "alice@example" || sts.Annotations[annOwner] != "alice@example" {
		t.Errorf("owner annotation missing")
	}
	for k, v := range sts.Spec.Template.Labels {
		if sts.Spec.Selector.MatchLabels[k] != v || svc.Spec.Selector[k] != v {
			t.Errorf("selector mismatch on %s", k)
		}
	}

	c := sts.Spec.Template.Spec.Containers[0]
	if c.Image != "itzg/minecraft-server:stable-java21" {
		t.Errorf("image = %s", c.Image)
	}
	env := envMap(c)
	if env["TYPE"] != "VANILLA" || env["VERSION"] != "1.21.4" || env["MEMORY"] != "3G" || env["EULA"] != "TRUE" {
		t.Errorf("env = %v", env)
	}
	if len(env[envRCONPass]) < 24 {
		t.Errorf("weak or missing RCON password")
	}
	lim := c.Resources.Limits[corev1.ResourceMemory]
	if want := resource.MustParse("4608Mi"); lim.Cmp(want) != 0 {
		t.Errorf("memory limit = %s, want heap + 1.5Gi = %s", lim.String(), want.String())
	}
	if _, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		t.Errorf("no CPU limit expected")
	}
	if len(c.EnvFrom) != 0 {
		t.Errorf("only CurseForge servers get the CF secret")
	}
}

func TestBuildModpacks(t *testing.T) {
	cf := &Request{Name: "atm", Type: CurseForge, Modpack: "https://www.curseforge.com/minecraft/modpacks/atm10", MemoryGiB: 8, Java: "21"}
	c := BuildStatefulSet(cf, testOpts).Spec.Template.Spec.Containers[0]
	env := envMap(c)
	if env["CF_PAGE_URL"] != cf.Modpack || env["TYPE"] != "AUTO_CURSEFORGE" {
		t.Errorf("env = %v", env)
	}
	if _, has := env["VERSION"]; has {
		t.Errorf("modpacks pick their own version")
	}
	if len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != "minecraft" {
		t.Errorf("CurseForge needs the CF_API_KEY secret")
	}

	mr := &Request{Name: "pack", Type: Modrinth, Modpack: "cobblemon-fabric", MemoryGiB: 6, Java: "21", OpName: "Steve", Mods: []string{"chunky", "lithium"}}
	env = envMap(BuildStatefulSet(mr, testOpts).Spec.Template.Spec.Containers[0])
	if env["MODRINTH_MODPACK"] != "cobblemon-fabric" || env["OPS"] != "Steve" || env["MODRINTH_PROJECTS"] != "chunky,lithium" {
		t.Errorf("env = %v", env)
	}
}

func TestPasswordsDiffer(t *testing.T) {
	r := &Request{Name: "a1b", Type: Vanilla, Version: "LATEST", MemoryGiB: 2, Java: "21"}
	a := envMap(BuildStatefulSet(r, testOpts).Spec.Template.Spec.Containers[0])[envRCONPass]
	b := envMap(BuildStatefulSet(r, testOpts).Spec.Template.Spec.Containers[0])[envRCONPass]
	if a == b {
		t.Errorf("RCON passwords must be random")
	}
}

func TestBuildProperties(t *testing.T) {
	r := &Request{Name: "props", Type: Vanilla, Version: "LATEST", MemoryGiB: 2, Java: "25", Props: []string{"pvp=false", "difficulty=hard"}}
	env := envMap(BuildStatefulSet(r, testOpts).Spec.Template.Spec.Containers[0])
	if env["CUSTOM_SERVER_PROPERTIES"] != "pvp=false\ndifficulty=hard" {
		t.Errorf("CUSTOM_SERVER_PROPERTIES = %q", env["CUSTOM_SERVER_PROPERTIES"])
	}
	r.Props = nil
	if _, has := envMap(BuildStatefulSet(r, testOpts).Spec.Template.Spec.Containers[0])["CUSTOM_SERVER_PROPERTIES"]; has {
		t.Errorf("no properties, no env var")
	}
}

func TestPodMemory(t *testing.T) {
	for heap, want := range map[int]int{1: 2560, 2: 3584, 3: 4608, 5: 6656, 6: 7987, 8: 10649} {
		if got := PodMemoryMi(heap); got != want {
			t.Errorf("heap %d GiB: %d Mi, want %d", heap, got, want)
		}
	}
}

package servers

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	ok := []Request{
		{Name: "survival", Type: Vanilla, MemoryGiB: 2},
		{Name: " Survival-2 ", Type: Paper, Version: "1.21.4", MemoryGiB: 3, Java: "21", OpName: "Steve_1"},
		{Name: "pack", Type: Modrinth, Modpack: "fabulously-optimized", MemoryGiB: 6},
		{Name: "pack2", Type: Modrinth, Modpack: "https://modrinth.com/modpack/cobblemon-fabric", MemoryGiB: 6},
		{Name: "atm", Type: CurseForge, Modpack: "https://www.curseforge.com/minecraft/modpacks/all-the-mods-10", MemoryGiB: 8},
		{Name: "snap", Type: Vanilla, Version: "snapshot", MemoryGiB: 2},
	}
	for _, r := range ok {
		if err := r.Normalize(8); err != nil {
			t.Errorf("%+v: unexpected error %v", r, err)
		}
	}

	bad := map[string]Request{
		"short name":       {Name: "ab", Type: Vanilla, MemoryGiB: 2},
		"dash at end":      {Name: "abc-", Type: Vanilla, MemoryGiB: 2},
		"dots":             {Name: "a.bc", Type: Vanilla, MemoryGiB: 2},
		"reserved":         {Name: "mc-router", Type: Vanilla, MemoryGiB: 2},
		"unknown type":     {Name: "abc", Type: "BUKKIT", MemoryGiB: 2},
		"bad version":      {Name: "abc", Type: Vanilla, Version: "1.21; rm -rf", MemoryGiB: 2},
		"too much memory":  {Name: "abc", Type: Vanilla, MemoryGiB: 9},
		"no memory":        {Name: "abc", Type: Vanilla},
		"bad java":         {Name: "abc", Type: Vanilla, MemoryGiB: 2, Java: "7"},
		"bad op":           {Name: "abc", Type: Vanilla, MemoryGiB: 2, OpName: "a b"},
		"no modpack":       {Name: "abc", Type: Modrinth, MemoryGiB: 6},
		"cf not a cf link": {Name: "abc", Type: CurseForge, Modpack: "https://evil.example/minecraft/modpacks/x", MemoryGiB: 6},
		"modrinth http":    {Name: "abc", Type: Modrinth, Modpack: "http://modrinth.com/modpack/x", MemoryGiB: 6},
	}
	for why, r := range bad {
		err := r.Normalize(8)
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: want a ValidationError, got %v", why, err)
		}
	}
}

func TestNormalizeDefaults(t *testing.T) {
	r := Request{Name: "abc", Type: Vanilla, MemoryGiB: 2, Modpack: "leftover"}
	if err := r.Normalize(8); err != nil {
		t.Fatal(err)
	}
	if r.Version != "LATEST" || r.Java != JavaAuto || r.Modpack != "" {
		t.Errorf("defaults not applied: %+v", r)
	}
	m := Request{Name: "abc", Type: Modrinth, Modpack: "x", Version: "1.20", MemoryGiB: 6}
	if err := m.Normalize(8); err != nil {
		t.Fatal(err)
	}
	if m.Version != "" {
		t.Errorf("modpack kept a version: %+v", m)
	}
}

func TestParseMods(t *testing.T) {
	got, err := ParseMods("fabric-api, lithium\n\nhttps://modrinth.com/mod/sodium\r\nlithium ferrite-core:mc1.21.4-7.0.2")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"fabric-api", "lithium", "sodium", "ferrite-core:mc1.21.4-7.0.2"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, _ := ParseMods("  \n "); len(got) != 0 {
		t.Errorf("blank: got %v", got)
	}
	for _, bad := range []string{"lith;ium", "a,$(reboot)", "x:", "https://evil.example/mod/x/../.."} {
		if _, err := ParseMods(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestModsOnlyForLoaders(t *testing.T) {
	v := Request{Name: "abc", Type: Vanilla, MemoryGiB: 2, ModsText: "lithium"}
	if err := v.Normalize(8); err != nil || v.Mods != nil {
		t.Errorf("vanilla keeps no mods: %v %v", v.Mods, err)
	}
	f := Request{Name: "abc", Type: Fabric, MemoryGiB: 2, ModsText: "fabric-api"}
	if err := f.Normalize(8); err != nil || len(f.Mods) != 1 {
		t.Errorf("fabric mods: %v %v", f.Mods, err)
	}
	if f.Java != JavaAuto {
		t.Errorf("default Java = %s, want auto", f.Java)
	}
}

func TestJavaForMinecraft(t *testing.T) {
	for v, want := range map[string]string{
		"LATEST": "25", "snapshot": "25", "26.1": "25", "26.1.2": "25",
		"1.21.11": "21", "1.21": "21", "1.20.5": "21", "1.20.6-rc1": "21",
		"1.20.4": "17", "1.20.1": "17", "1.18.2": "17", "1.17.1": "17",
		"1.16.5": "8", "1.12.2": "8", "1.7.10": "8",
	} {
		if got, ok := JavaForMinecraft(v); !ok || got != want {
			t.Errorf("%s: got %q %v, want %s", v, got, ok, want)
		}
	}
	for _, v := range []string{"", "1", "abc", "24w14a", "2.0"} {
		if got, ok := JavaForMinecraft(v); ok {
			t.Errorf("%q: got %s, want not ok", v, got)
		}
	}
}

func TestPickJava(t *testing.T) {
	r := Request{Type: Forge, Version: "1.12.2", Java: JavaAuto}
	if r.PickJava(""); r.Java != "8" {
		t.Errorf("forge 1.12.2: %s", r.Java)
	}
	p := Request{Type: CurseForge, Java: JavaAuto}
	if guessed := p.PickJava("1.20.1"); guessed || p.Java != "17" {
		t.Errorf("modpack on 1.20.1: %s %v", p.Java, guessed)
	}
	u := Request{Type: CurseForge, Java: JavaAuto}
	if guessed := u.PickJava(""); !guessed || u.Java != FallbackJava {
		t.Errorf("unknown modpack: %s %v", u.Java, guessed)
	}
	c := Request{Type: Vanilla, Version: "1.12.2", Java: "17"}
	if c.PickJava(""); c.Java != "17" {
		t.Errorf("explicit Java overridden: %s", c.Java)
	}
}

func TestParseProperties(t *testing.T) {
	got, err := ParseProperties("difficulty = hard\r\n\n# comment\nmotd=Hi = there\npvp=false\ndifficulty=peaceful\nlevel-seed=")
	if err != nil {
		t.Fatal(err)
	}
	want := "difficulty=peaceful|motd=Hi = there|pvp=false|level-seed="
	if strings.Join(got, "|") != want {
		t.Errorf("got %q, want %q", strings.Join(got, "|"), want)
	}
	for _, bad := range []string{"novalue", "=x", "bad key=1", "rcon.port=1", "server-port=25566", "enable-rcon=false", "a=" + strings.Repeat("x", 257)} {
		if _, err := ParseProperties(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
	if _, err := ParseProperties(strings.Repeat("a=1\n", 60)); err != nil {
		t.Errorf("duplicates count once: %v", err)
	}
}

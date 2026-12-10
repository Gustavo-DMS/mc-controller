package servers

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Type is the itzg/minecraft-server TYPE.
type Type string

const (
	Vanilla    Type = "VANILLA"
	Paper      Type = "PAPER"
	Fabric     Type = "FABRIC"
	Forge      Type = "FORGE"
	NeoForge   Type = "NEOFORGE"
	Modrinth   Type = "MODRINTH"
	CurseForge Type = "AUTO_CURSEFORGE"
)

type TypeInfo struct {
	Type    Type
	Label   string
	Modpack bool
	// Mods: the server loads mods or plugins, so MODRINTH_PROJECTS applies.
	// Vanilla has no loader; CurseForge packs use their own mod list.
	Mods bool
}

// Types in the order the form shows them.
var Types = []TypeInfo{
	{Vanilla, "Vanilla", false, false},
	{Paper, "Paper (plugins)", false, true},
	{Fabric, "Fabric (mods)", false, true},
	{Forge, "Forge (mods)", false, true},
	{NeoForge, "NeoForge (mods)", false, true},
	{Modrinth, "Modrinth modpack", true, true},
	{CurseForge, "CurseForge modpack", true, false},
}

func typeInfo(t Type) (TypeInfo, bool) {
	for _, ti := range Types {
		if ti.Type == t {
			return ti, true
		}
	}
	return TypeInfo{}, false
}

// MaxMods caps the Modrinth project list.
const MaxMods = 100

// Request is what a user asks for in the "new server" form.
type Request struct {
	Name      string
	Owner     string // Authelia username
	Type      Type
	Version   string // Minecraft version, for non-modpack types
	Modpack   string // Modrinth slug/URL or CurseForge page URL
	MemoryGiB int
	Java      string // a JavaVersions entry, or JavaAuto until PickJava
	OpName    string // Minecraft username made operator, optional
	ModsText  string // as typed: Modrinth projects, comma/space/newline separated
	Mods      []string
	PropsText string   // as typed: extra server.properties lines
	Props     []string // key=value
	MCVersion string   // a modpack's Minecraft version, if looked up (PickJava)
}

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{1,18}[a-z0-9])$`)
	versionRe = regexp.MustCompile(`^(LATEST|SNAPSHOT|[0-9][0-9A-Za-z.\-]{0,30})$`)
	mcUserRe  = regexp.MustCompile(`^[A-Za-z0-9_]{3,16}$`)
	slugRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	// A Modrinth project, optionally pinned: "lithium" or "lithium:mc1.21.4-0.14.3".
	projectRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}(:[A-Za-z0-9._+-]{1,64})?$`)
)

// Reserved names: Services that already exist in the namespace, or hostnames
// that would be confusing.
var reserved = map[string]bool{
	"mc-router": true, "mc-controller": true, "www": true, "mc": true, "api": true,
}

// ValidationError is shown to the user as-is.
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &ValidationError{fmt.Sprintf(format, a...)} }

// Normalize trims the request and fills in defaults, then validates it.
func (r *Request) Normalize(maxMemoryGiB int) error {
	r.Name = strings.ToLower(strings.TrimSpace(r.Name))
	r.Version = strings.TrimSpace(r.Version)
	r.Modpack = strings.TrimSpace(r.Modpack)
	r.OpName = strings.TrimSpace(r.OpName)
	if r.Java == "" {
		r.Java = JavaAuto
	}

	if !nameRe.MatchString(r.Name) {
		return invalid("Name: 3-20 characters, lowercase letters, digits and dashes, not starting or ending with a dash.")
	}
	if reserved[r.Name] {
		return invalid("The name %q is reserved, pick another.", r.Name)
	}
	ti, ok := typeInfo(r.Type)
	if !ok {
		return invalid("Unknown server type.")
	}
	if ti.Modpack {
		r.Version = ""
		if err := r.validateModpack(); err != nil {
			return err
		}
	} else {
		r.Modpack = ""
		if r.Version == "" {
			r.Version = "LATEST"
		}
		if strings.EqualFold(r.Version, "latest") || strings.EqualFold(r.Version, "snapshot") {
			r.Version = strings.ToUpper(r.Version)
		}
		if !versionRe.MatchString(r.Version) {
			return invalid("Version: LATEST, SNAPSHOT or a version like 1.21.4.")
		}
	}
	if r.MemoryGiB < 1 || r.MemoryGiB > maxMemoryGiB {
		return invalid("Memory: between 1 and %d GB.", maxMemoryGiB)
	}
	if r.Java != JavaAuto && !ValidJava(r.Java) {
		return invalid("Unknown Java version.")
	}
	if r.OpName != "" && !mcUserRe.MatchString(r.OpName) {
		return invalid("Minecraft username: 3-16 letters, digits or underscores.")
	}
	r.Mods = nil
	if ti.Mods {
		mods, err := ParseMods(r.ModsText)
		if err != nil {
			return err
		}
		r.Mods = mods
	}
	props, err := ParseProperties(r.PropsText)
	if err != nil {
		return err
	}
	r.Props = props
	return nil
}

// SupportsMods reports whether servers of type t take a mod/plugin list.
func SupportsMods(t Type) bool { ti, _ := typeInfo(t); return ti.Mods }

// ParseMods splits a list of Modrinth projects typed by a user. Full
// modrinth.com links are reduced to their slug; duplicates are dropped.
func ParseMods(s string) ([]string, error) {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t'
	})
	seen := map[string]bool{}
	var out []string
	for _, f := range fields {
		if u, err := url.Parse(f); err == nil && u.Host == "modrinth.com" {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(parts) >= 2 {
				f = parts[1]
			}
		}
		if !projectRe.MatchString(f) {
			return nil, invalid("Mods: %q isn't a Modrinth project name. Use the name from its link, like lithium for modrinth.com/mod/lithium.", f)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	if len(out) > MaxMods {
		return nil, invalid("Mods: at most %d.", MaxMods)
	}
	return out, nil
}

func (r *Request) validateModpack() error {
	switch r.Type {
	case Modrinth:
		if slugRe.MatchString(r.Modpack) {
			return nil
		}
		if u, err := url.Parse(r.Modpack); err == nil && u.Scheme == "https" && u.Host == "modrinth.com" &&
			(strings.HasPrefix(u.Path, "/modpack/") || strings.HasPrefix(u.Path, "/project/")) {
			return nil
		}
		return invalid("Modpack: a Modrinth modpack slug (e.g. fabulously-optimized) or its https://modrinth.com/modpack/... link.")
	case CurseForge:
		if u, err := url.Parse(r.Modpack); err == nil && u.Scheme == "https" &&
			(u.Host == "www.curseforge.com" || u.Host == "curseforge.com") &&
			strings.HasPrefix(u.Path, "/minecraft/modpacks/") {
			return nil
		}
		return invalid("Modpack: the CurseForge page link, like https://www.curseforge.com/minecraft/modpacks/all-the-mods-10.")
	}
	return nil
}

// Image is the itzg/minecraft-server image for the request's Java version.
func (r *Request) Image() string { return JavaImage(r.Java) }

// JavaImage is the itzg/minecraft-server image for a Java version.
func JavaImage(java string) string { return "itzg/minecraft-server:stable-java" + java }

// MemoryOptions lists the GB choices for the form.
func MemoryOptions(max int) []int {
	var out []int
	for i := 1; i <= max; i++ {
		out = append(out, i)
	}
	return out
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func itoa(n int) string { return strconv.Itoa(n) }

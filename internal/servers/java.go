package servers

import (
	"strconv"
	"strings"
)

// JavaVersions offered, newest first. Each maps to itzg/minecraft-server:stable-java<N>.
var JavaVersions = []string{"25", "21", "17", "11", "8"}

// JavaAuto asks the controller to pick Java from the Minecraft version (or,
// for modpacks, from the version the pack is built for).
const JavaAuto = "auto"

// FallbackJava is used when the Minecraft version can't be worked out (a
// modpack lookup failed). It runs 1.18 through 1.21, where most modpacks are.
const FallbackJava = "21"

// ValidJava reports whether j is a Java version a server can run.
func ValidJava(j string) bool { return contains(JavaVersions, j) }

// JavaForMinecraft is the Java a Minecraft version needs:
//
//	1.16.5 and older: 8 (Forge before 1.17 runs only on 8)
//	1.17 - 1.20.4:    17
//	1.20.5 - 1.21.x:  21
//	26.1 and newer:   25 (and LATEST / SNAPSHOT)
//
// ok is false when v isn't a version it recognizes.
func JavaForMinecraft(v string) (java string, ok bool) {
	v = strings.TrimSpace(v)
	switch strings.ToUpper(v) {
	case "LATEST", "SNAPSHOT":
		return "25", true
	}
	// "1.20.5-pre1" → 1, 20, 5
	v, _, _ = strings.Cut(v, "-")
	parts := strings.Split(v, ".")
	nums := make([]int, 3)
	for i := 0; i < len(parts) && i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return "", false
		}
		nums[i] = n
	}
	if len(parts) < 2 {
		return "", false
	}
	major, minor, patch := nums[0], nums[1], nums[2]
	switch {
	case major >= 26:
		return "25", true
	case major != 1:
		return "", false
	case minor < 17:
		return "8", true
	case minor < 20 || (minor == 20 && patch < 5):
		return "17", true
	}
	return "21", true
}

// PickJava replaces JavaAuto with a concrete version. mcVersion is the
// Minecraft version a modpack targets ("" if unknown); plain servers use
// their own Version. It reports whether it had to fall back to a guess.
func (r *Request) PickJava(mcVersion string) (guessed bool) {
	if mcVersion != "" {
		r.MCVersion = mcVersion
	}
	if r.Java != JavaAuto {
		return false
	}
	if mcVersion == "" {
		mcVersion = r.Version
	}
	if j, ok := JavaForMinecraft(mcVersion); ok {
		r.Java = j
		return false
	}
	r.Java = FallbackJava
	return true
}

package servers

import (
	"regexp"
	"strings"
)

// MaxProperties caps the custom server.properties lines.
const MaxProperties = 50

var propKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// blockedProperties would cut the server off from mc-router or the console.
// Custom properties are applied after the image's own, so they'd win.
var blockedProperties = map[string]string{
	"server-port":   "players reach the server on its standard port",
	"server-ip":     "the server must listen on every address",
	"enable-rcon":   "the console needs RCON",
	"rcon.port":     "the console needs RCON",
	"rcon.password": "the console needs RCON",
	"query.port":    "it must stay on the standard port",
}

// ParseProperties reads custom server.properties lines as typed: one
// key=value per line, blank lines and # comments skipped. A key given twice
// keeps its last value, in the place it first appeared.
func ParseProperties(s string) ([]string, error) {
	var keys []string
	vals := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, found := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !found {
			return nil, invalid("server.properties: %q needs to be name=value.", line)
		}
		if !propKeyRe.MatchString(k) {
			return nil, invalid("server.properties: %q isn't a property name.", k)
		}
		if why, ok := blockedProperties[k]; ok {
			return nil, invalid("server.properties: %s can't be changed here: %s.", k, why)
		}
		if len(v) > 256 {
			return nil, invalid("server.properties: the value of %s is too long (at most 256 characters).", k)
		}
		if _, seen := vals[k]; !seen {
			keys = append(keys, k)
		}
		vals[k] = v
	}
	if len(keys) > MaxProperties {
		return nil, invalid("server.properties: at most %d lines.", MaxProperties)
	}
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k + "=" + vals[k]
	}
	return out, nil
}

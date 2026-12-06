// Package modpacks asks Modrinth and CurseForge which Minecraft version a
// modpack is built for, so the controller can pick the Java it needs. It looks
// at the version itzg/minecraft-server installs by default: the newest
// release on Modrinth, the main file on CurseForge (or the file in the link).
package modpacks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const userAgent = "minecraft-server-portal/1.0"

type Resolver struct {
	HTTP        *http.Client
	ModrinthAPI string // default https://api.modrinth.com
	CurseAPI    string // default https://api.curseforge.com
	CFKey       string // CurseForge API key; without it CurseForge lookups fail
}

func New(cfKey string) *Resolver {
	return &Resolver{
		HTTP:        &http.Client{Timeout: 8 * time.Second},
		ModrinthAPI: "https://api.modrinth.com",
		CurseAPI:    "https://api.curseforge.com",
		CFKey:       cfKey,
	}
}

var (
	ErrNoKey    = errors.New("no CurseForge API key")
	ErrNotFound = errors.New("modpack not found")
	mcVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)
	cfFileIDRe  = regexp.MustCompile(`^[0-9]{1,12}$`)
	mrSegmentRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// Modrinth returns the Minecraft version of a Modrinth modpack, given as a
// slug or a modrinth.com link (optionally to one version of it).
func (r *Resolver) Modrinth(ctx context.Context, ref string) (string, error) {
	slug, version := ref, ""
	if u, err := url.Parse(ref); err == nil && u.Host != "" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) < 2 {
			return "", ErrNotFound
		}
		slug = parts[1]
		if len(parts) >= 4 && parts[2] == "version" {
			version = parts[3]
		}
	}
	if !mrSegmentRe.MatchString(slug) || (version != "" && !mrSegmentRe.MatchString(version)) {
		return "", ErrNotFound
	}
	type mrVersion struct {
		VersionType  string   `json:"version_type"`
		GameVersions []string `json:"game_versions"`
	}
	base := r.ModrinthAPI + "/v2/project/" + url.PathEscape(slug) + "/version"
	if version != "" {
		var v mrVersion
		if err := r.get(ctx, base+"/"+url.PathEscape(version), nil, &v); err != nil {
			return "", err
		}
		return newest(v.GameVersions)
	}
	var vs []mrVersion // newest first
	if err := r.get(ctx, base, nil, &vs); err != nil {
		return "", err
	}
	for _, v := range vs {
		if v.VersionType == "release" {
			return newest(v.GameVersions)
		}
	}
	if len(vs) > 0 {
		return newest(vs[0].GameVersions)
	}
	return "", ErrNotFound
}

// CurseForge returns the Minecraft version of a CurseForge modpack, given its
// page link (optionally to one file: .../modpacks/<slug>/files/<id>).
func (r *Resolver) CurseForge(ctx context.Context, pageURL string) (string, error) {
	if r.CFKey == "" {
		return "", ErrNoKey
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return "", ErrNotFound
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/") // minecraft modpacks <slug> [files <id>]
	if len(parts) < 3 || !mrSegmentRe.MatchString(parts[2]) {
		return "", ErrNotFound
	}
	slug, fileID := parts[2], ""
	if len(parts) >= 5 && parts[3] == "files" && cfFileIDRe.MatchString(parts[4]) {
		fileID = parts[4]
	}
	hdr := http.Header{"x-api-key": {r.CFKey}}

	var search struct {
		Data []struct {
			ID          int `json:"id"`
			MainFileID  int `json:"mainFileId"`
			LatestFiles []struct {
				ID           int      `json:"id"`
				GameVersions []string `json:"gameVersions"`
			} `json:"latestFiles"`
			LatestFilesIndexes []struct {
				GameVersion string `json:"gameVersion"`
			} `json:"latestFilesIndexes"`
		} `json:"data"`
	}
	q := url.Values{"gameId": {"432"}, "classId": {"4471"}, "slug": {slug}} // 432 Minecraft, 4471 modpacks
	if err := r.get(ctx, r.CurseAPI+"/v1/mods/search?"+q.Encode(), hdr, &search); err != nil {
		return "", err
	}
	if len(search.Data) == 0 {
		return "", ErrNotFound
	}
	mod := search.Data[0]
	if fileID != "" {
		var file struct {
			Data struct {
				GameVersions []string `json:"gameVersions"`
			} `json:"data"`
		}
		if err := r.get(ctx, fmt.Sprintf("%s/v1/mods/%d/files/%s", r.CurseAPI, mod.ID, fileID), hdr, &file); err != nil {
			return "", err
		}
		return newest(file.Data.GameVersions)
	}
	for _, f := range mod.LatestFiles {
		if f.ID == mod.MainFileID {
			if v, err := newest(f.GameVersions); err == nil {
				return v, nil
			}
		}
	}
	var idx []string
	for _, i := range mod.LatestFilesIndexes {
		idx = append(idx, i.GameVersion)
	}
	return newest(idx)
}

// newest picks the highest Minecraft version in a list that also holds
// loaders and such ("Forge", "Server", "1.12.2").
func newest(vs []string) (string, error) {
	best := ""
	for _, v := range vs {
		if mcVersionRe.MatchString(v) && (best == "" || less(best, v)) {
			best = v
		}
	}
	if best == "" {
		return "", errors.New("no Minecraft version listed")
	}
	return best, nil
}

func less(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(as) {
			fmt.Sscan(as[i], &x)
		}
		if i < len(bs) {
			fmt.Sscan(bs[i], &y)
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func (r *Resolver) get(ctx context.Context, u string, hdr http.Header, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	for k, v := range hdr {
		req.Header[http.CanonicalHeaderKey(k)] = v
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", req.URL.Host, resp.Status)
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 8<<20)).Decode(out)
}

// Package config reads the controller's settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

type Config struct {
	Addr      string // listen address
	Namespace string // where servers live (the controller's own namespace by default)
	Domain    string // servers are reachable at <name>.<Domain>

	AdminGroup string // Authelia group that sees and manages every server
	DevUser    string // local development only: act as this user when no Remote-User header

	MaxServersPerUser int // servers a non-admin may own (sleeping ones count)
	MaxMemoryGiB      int // heap a single server may ask for

	// SleepAfter is only shown to users: mc-router's AUTO_SCALE_DOWN_AFTER
	// does the actual scaling, so keep the two equal.
	SleepAfter time.Duration

	StorageClass string
	StorageSize  resource.Quantity
	QuotaName    string // ResourceQuota shown on the page
	CFSecret     string // Secret holding CF_API_KEY for CurseForge modpacks
	// CFAPIKey lets the controller look up which Minecraft version a
	// CurseForge modpack needs, to pick its Java. Optional.
	CFAPIKey string

	// Maps (BlueMap). Off unless MapsClaim is set.
	MapsClaim   string // PVC the renders write to, mounted in the controller at MapsDir
	MapsDir     string
	MapImage    string // BlueMap CLI image, pinned
	MapTimeZone string // nightly render schedule's time zone
}

func Load() (Config, error) {
	c := Config{
		Addr:         env("ADDR", ":8080"),
		Namespace:    env("NAMESPACE", ""),
		Domain:       env("SERVER_DOMAIN", "mc.gustavodms.com.br"),
		AdminGroup:   env("ADMIN_GROUP", "admins"),
		DevUser:      env("DEV_USER", ""),
		StorageClass: env("STORAGE_CLASS", "local-path"),
		QuotaName:    env("QUOTA_NAME", "minecraft"),
		CFSecret:     env("CF_SECRET", "minecraft"),
		CFAPIKey:     env("CF_API_KEY", ""),
		MapsClaim:    env("MAPS_CLAIM", ""),
		MapsDir:      env("MAPS_DIR", "/maps"),
		MapImage:     env("MAP_IMAGE", "ghcr.io/bluemap-minecraft/bluemap:v5.31"),
		MapTimeZone:  env("MAP_TIMEZONE", ""),
	}
	var err error
	if c.MaxServersPerUser, err = envInt("MAX_SERVERS_PER_USER", 3); err != nil {
		return c, err
	}
	if c.MaxMemoryGiB, err = envInt("MAX_MEMORY_GIB", 8); err != nil {
		return c, err
	}
	if c.SleepAfter, err = time.ParseDuration(env("SLEEP_AFTER", "15m")); err != nil || c.SleepAfter <= 0 {
		return c, fmt.Errorf("SLEEP_AFTER: want a duration like 15m or 12h, got %q", env("SLEEP_AFTER", ""))
	}
	if c.StorageSize, err = resource.ParseQuantity(env("STORAGE_SIZE", "10Gi")); err != nil {
		return c, fmt.Errorf("STORAGE_SIZE: %w", err)
	}
	if c.Namespace == "" {
		// In a pod: the ServiceAccount's namespace.
		b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			c.Namespace = "minecraft"
		} else {
			c.Namespace = strings.TrimSpace(string(b))
		}
	}
	return c, nil
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) (int, error) {
	v := env(k, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s: want a positive integer, got %q", k, v)
	}
	return n, nil
}

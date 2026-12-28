package utils

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// ResolveDir picks a data directory: envValue if set, otherwise defaultDir.
// Older releases defaulted to legacyDir; when defaultDir doesn't exist yet but
// legacyDir does, legacyDir is returned with usedLegacy set so existing
// installs keep their data and the caller can warn.
func ResolveDir(envValue, defaultDir, legacyDir string) (dir string, usedLegacy bool) {
	if envValue != "" {
		return envValue, false
	}
	if legacyDir != "" && !dirExists(defaultDir) && dirExists(legacyDir) {
		return legacyDir, true
	}
	return defaultDir, false
}

// ParseLogLevel parses LOG_LEVEL: debug, info, warn or error, in any case.
// Empty means info.
func ParseLogLevel(s string) (slog.Level, error) {
	var level slog.Level
	if strings.TrimSpace(s) == "" {
		return slog.LevelInfo, nil
	}
	if err := level.UnmarshalText([]byte(strings.TrimSpace(s))); err != nil {
		return slog.LevelInfo, fmt.Errorf("LOG_LEVEL %q is not one of debug, info, warn or error", s)
	}
	return level, nil
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

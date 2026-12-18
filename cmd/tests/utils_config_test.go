package tests

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"scutum/cmd/internal/utils"
)

func TestParseLogLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"":      slog.LevelInfo,
		"debug": slog.LevelDebug,
		"INFO":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
	}
	for in, want := range cases {
		got, err := utils.ParseLogLevel(in)
		if err != nil || got != want {
			t.Errorf("ParseLogLevel(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := utils.ParseLogLevel("verbose"); err == nil {
		t.Error("unknown level should be an error")
	}
}

func TestResolveDir(t *testing.T) {
	dir := t.TempDir()
	def := filepath.Join(dir, "data")
	legacy := filepath.Join(dir, "legacy")

	if got, _ := utils.ResolveDir("/env/path", def, legacy); got != "/env/path" {
		t.Errorf("env value should win, got %s", got)
	}
	if got, used := utils.ResolveDir("", def, legacy); got != def || used {
		t.Errorf("fresh install should use the new default, got %s (legacy=%v)", got, used)
	}

	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, used := utils.ResolveDir("", def, legacy); got != legacy || !used {
		t.Errorf("existing legacy dir should be kept, got %s (legacy=%v)", got, used)
	}

	if err := os.Mkdir(def, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, used := utils.ResolveDir("", def, legacy); got != def || used {
		t.Errorf("once the new default exists it wins, got %s (legacy=%v)", got, used)
	}
}

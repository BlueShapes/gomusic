package player

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestVolumesSurvivePlayerAndManagerReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "volumes.json")
	manager, err := NewManager(nil, nil, slog.Default(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Remove(1) })
	first := manager.GetOrCreate(1)
	if first.Volume() != 100 {
		t.Fatalf("new guild's volume = %d, want 100", first.Volume())
	}

	// Independent guild changes may arrive at the same time.
	setFirst := make(chan error, 1)
	go func() {
		_, err := manager.SetVolume(1, 75)
		setFirst <- err
	}()
	_, secondErr := manager.SetVolume(2, 125)
	if err := <-setFirst; err != nil {
		t.Fatal(err)
	}
	if secondErr != nil {
		t.Fatal(secondErr)
	}
	if first.Volume() != 75 {
		t.Fatalf("active player's volume = %d, want 75", first.Volume())
	}

	manager.Remove(1)
	if replacement := manager.GetOrCreate(1); replacement == first || replacement.Volume() != 75 {
		t.Fatalf("replacement player's volume = %d, want 75", replacement.Volume())
	}
	if _, err := manager.SetVolume(1, 0); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewManager(nil, nil, slog.Default(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		reopened.Remove(1)
		reopened.Remove(2)
	})
	if got := reopened.GetOrCreate(1).Volume(); got != 0 {
		t.Errorf("guild 1 after restart = %d, want 0", got)
	}
	if got := reopened.GetOrCreate(2).Volume(); got != 125 {
		t.Errorf("guild 2 after restart = %d, want 125", got)
	}
	if got := reopened.Volume(3); got != 100 {
		t.Errorf("unconfigured guild's volume = %d, want 100", got)
	}
}

func TestFailedVolumeSaveDoesNotApplyTheChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "volumes.json")
	manager, err := NewManager(nil, nil, slog.Default(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := manager.GetOrCreate(1)
	t.Cleanup(func() { manager.Remove(1) })
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}

	if _, err := manager.SetVolume(1, 75); err == nil {
		t.Fatal("volume change succeeded with a directory occupying the settings file")
	}
	if manager.Volume(1) != 100 || p.Volume() != 100 {
		t.Fatalf("failed write changed guild or player volume: %d, %d", manager.Volume(1), p.Volume())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("temporary volume file was left behind: %v, %v", entries, err)
	}
}

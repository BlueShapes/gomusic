package player

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/disgoorg/snowflake/v2"
)

func loadVolumes(path string) (map[snowflake.ID]int, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[snowflake.ID]int), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read guild volume settings: %w", err)
	}

	var volumes map[snowflake.ID]int
	if err := json.Unmarshal(data, &volumes); err != nil {
		return nil, fmt.Errorf("parse guild volume settings: %w", err)
	}
	if volumes == nil {
		return nil, errors.New("guild volume settings must be a JSON object")
	}
	for guildID, percent := range volumes {
		if percent < 0 || percent > 200 {
			return nil, fmt.Errorf("guild %s has invalid saved volume %d", guildID, percent)
		}
	}
	return volumes, nil
}

func saveVolumes(path string, volumes map[snowflake.ID]int) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create guild volume directory: %w", err)
	}
	f, err := os.CreateTemp(dir, ".volumes-*")
	if err != nil {
		return fmt.Errorf("create temporary volume settings: %w", err)
	}
	defer os.Remove(f.Name())
	writeErr := json.NewEncoder(f).Encode(volumes)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("write guild volume settings: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("replace guild volume settings: %w", err)
	}
	return nil
}

// Package playset stores per-user named playlist sources and their last
// successfully resolved track snapshots.
package playset

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/disgoorg/snowflake/v2"
)

var (
	ErrNotFound    = errors.New("playset not found")
	ErrExists      = errors.New("playset already exists")
	ErrInvalidName = errors.New("invalid playset name")
)

// Set contains a user's playset settings and its latest reference snapshot.
// Tracks is a cache. Playback must resolve URLs again before using it.
type Set struct {
	Name    string   `json:"name"`
	URLs    []string `json:"urls"`
	Shuffle bool     `json:"shuffle"`
	// SourcesUpdatedAt rejects refreshes that began before the current URL set.
	SourcesUpdatedAt time.Time     `json:"sources_updated_at,omitempty"`
	Tracks           []audio.Track `json:"tracks,omitempty"`
	CachedAt         time.Time     `json:"cached_at,omitempty"`
	CacheCount       int           `json:"-"`
}

// Edit contains the optional fields changed by one edit request.
type Edit struct {
	Name    *string
	URLs    *[]string
	Shuffle *bool
}

// Store serializes operations and persists each user's playsets in one JSON
// file. Callers share one Store so updates and snapshots are coordinated.
type Store struct {
	dir string
	mu  sync.Mutex
}

func New(dir string) *Store {
	return &Store{dir: dir}
}

func (s *Store) Register(user snowflake.ID, name string, urls []string, shuffle bool) error {
	key, err := nameKey(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return err
	}
	if _, exists := findSetKey(sets, name); exists {
		return ErrExists
	}
	sets[key] = Set{Name: strings.TrimSpace(name), URLs: cloneStrings(urls), Shuffle: shuffle, SourcesUpdatedAt: time.Now().UTC()}
	return s.writeLocked(user, sets)
}

func (s *Store) Get(user snowflake.ID, name string) (Set, error) {
	key, err := nameKey(name)
	if err != nil {
		return Set{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return Set{}, err
	}
	key, exists := findSetKey(sets, name)
	if !exists {
		return Set{}, ErrNotFound
	}
	set := sets[key]
	return cloneSet(set), nil
}

func (s *Store) List(user snowflake.ID) ([]Set, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return nil, err
	}
	result := make([]Set, 0, len(sets))
	for _, set := range sets {
		listed := set
		listed.URLs = slices.Clone(set.URLs)
		listed.CacheCount = len(set.Tracks)
		listed.Tracks = nil
		result = append(result, listed)
	}
	sort.Slice(result, func(i, j int) bool {
		return nameKeyUnchecked(result[i].Name) < nameKeyUnchecked(result[j].Name)
	})
	return result, nil
}

func (s *Store) Edit(user snowflake.ID, name string, change Edit) error {
	_, err := nameKey(name)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return err
	}
	key, exists := findSetKey(sets, name)
	if !exists {
		return ErrNotFound
	}
	set := sets[key]

	newKey := key
	if change.Name != nil {
		newKey, err = nameKey(*change.Name)
		if err != nil {
			return err
		}
		if existingKey, exists := findSetKey(sets, *change.Name); exists && existingKey != key {
			return ErrExists
		}
		if _, exists := sets[newKey]; exists && newKey != key {
			return ErrExists
		}
		set.Name = strings.TrimSpace(*change.Name)
	}
	if change.URLs != nil {
		set.URLs = cloneStrings(*change.URLs)
		set.SourcesUpdatedAt = time.Now().UTC()
		set.Tracks = nil
		set.CachedAt = time.Time{}
	}
	if change.Shuffle != nil {
		set.Shuffle = *change.Shuffle
	}

	if newKey != key {
		delete(sets, key)
	}
	sets[newKey] = set
	return s.writeLocked(user, sets)
}

func (s *Store) Delete(user snowflake.ID, name string) error {
	_, err := nameKey(name)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return err
	}
	key, exists := findSetKey(sets, name)
	if !exists {
		return ErrNotFound
	}
	delete(sets, key)
	return s.writeLocked(user, sets)
}

// SaveCache stores a successful refresh only while the named sources still
// match. Older refreshes cannot replace snapshots written by newer ones.
func (s *Store) SaveCache(user snowflake.ID, name string, urls []string, tracks []audio.Track, startedAt time.Time) error {
	_, err := nameKey(name)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return err
	}
	key, exists := findSetKey(sets, name)
	if !exists {
		return ErrNotFound
	}
	set := sets[key]
	if !slices.Equal(set.URLs, urls) || startedAt.IsZero() || startedAt.Before(set.SourcesUpdatedAt) || !startedAt.After(set.CachedAt) {
		return nil
	}
	set.Tracks = slices.Clone(tracks)
	set.CachedAt = startedAt
	sets[key] = set
	return s.writeLocked(user, sets)
}

func (s *Store) path(user snowflake.ID) string {
	return filepath.Join(s.dir, user.String()+".json")
}

func (s *Store) readLocked(user snowflake.ID) (map[string]Set, error) {
	data, err := os.ReadFile(s.path(user))
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]Set), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read playsets for user %s: %w", user, err)
	}
	var sets map[string]Set
	if err := json.Unmarshal(data, &sets); err != nil {
		return nil, fmt.Errorf("parse playsets for user %s: %w", user, err)
	}
	if sets == nil {
		return nil, errors.New("playset file must contain a JSON object")
	}
	return sets, nil
}

func (s *Store) writeLocked(user snowflake.ID, sets map[string]Set) error {
	path := s.path(user)
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return fmt.Errorf("create playset directory: %w", err)
	}
	file, err := os.CreateTemp(s.dir, ".playsets-*")
	if err != nil {
		return fmt.Errorf("create temporary playset file: %w", err)
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(sets)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("write playsets for user %s: %w", user, err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace playsets for user %s: %w", user, err)
	}
	return nil
}

func nameKey(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 64 {
		return "", ErrInvalidName
	}
	return strings.ToLower(name), nil
}

func nameKeyUnchecked(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func findSetKey(sets map[string]Set, name string) (string, bool) {
	key := nameKeyUnchecked(name)
	_, exists := sets[key]
	return key, exists
}

func cloneSet(set Set) Set {
	set.URLs = slices.Clone(set.URLs)
	set.Tracks = slices.Clone(set.Tracks)
	return set
}

func cloneStrings(values []string) []string {
	return slices.Clone(values)
}

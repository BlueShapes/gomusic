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
	ErrNotFound        = errors.New("playset not found")
	ErrExists          = errors.New("playset already exists")
	ErrInvalidName     = errors.New("invalid playset name")
	ErrSourceNotFound  = errors.New("playset source not found")
	ErrSourceAmbiguous = errors.New("playset source URL is ambiguous")
	ErrInvalidSources  = errors.New("invalid playset source numbering")
)

// Set contains a user's playset settings and its latest reference snapshot.
// Tracks is a cache. Playback must resolve URLs again before using it.
type Set struct {
	Name    string   `json:"name"`
	URLs    []string `json:"urls"`
	Shuffle bool     `json:"shuffle"`
	// SourceNumbers aligns with URLs and preserves each source's stable number.
	// NextSourceNumber is monotonic so removed numbers are never reused.
	SourceNumbers    []int `json:"source_numbers"`
	NextSourceNumber int   `json:"next_source_number"`
	// SourcesUpdatedAt rejects refreshes that began before the current URL set.
	SourcesUpdatedAt time.Time     `json:"sources_updated_at,omitempty"`
	Tracks           []audio.Track `json:"tracks,omitempty"`
	CachedAt         time.Time     `json:"cached_at,omitempty"`
	CacheCount       int           `json:"-"`
}

// Source is one ordered URL in a saved playset.
type Source struct {
	Number int
	URL    string
}

// Sources returns URLs with their stable source numbers. Legacy playsets that
// predate source numbering are assigned deterministic numbers in URL order.
func (set Set) Sources() []Source {
	sources := make([]Source, len(set.URLs))
	for i, url := range set.URLs {
		sources[i] = Source{Number: set.SourceNumbers[i], URL: url}
	}
	return sources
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
	set := Set{Name: strings.TrimSpace(name), URLs: cloneStrings(urls), Shuffle: shuffle, SourcesUpdatedAt: time.Now().UTC()}
	set.SourceNumbers = make([]int, len(set.URLs))
	for i := range set.URLs {
		set.SourceNumbers[i] = i + 1
	}
	set.NextSourceNumber = len(set.URLs) + 1
	sets[key] = set
	return s.writeLocked(user, sets)
}

// AddURL appends a source and assigns it a never-before-used number.
func (s *Store) AddURL(user snowflake.ID, name, sourceURL string) (Source, error) {
	if _, err := nameKey(name); err != nil {
		return Source{}, err
	}
	if sourceURL == "" {
		return Source{}, ErrSourceNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return Source{}, err
	}
	key, exists := findSetKey(sets, name)
	if !exists {
		return Source{}, ErrNotFound
	}
	set := sets[key]
	source := Source{Number: set.NextSourceNumber, URL: sourceURL}
	set.URLs = append(set.URLs, sourceURL)
	set.SourceNumbers = append(set.SourceNumbers, source.Number)
	set.NextSourceNumber = source.Number + 1
	invalidateCache(&set)
	sets[key] = set
	if err := s.writeLocked(user, sets); err != nil {
		return Source{}, err
	}
	return source, nil
}

// RemoveURL removes a source by positive number or exact URL. When number is
// positive it takes precedence; URL matching must be unique to be removable.
func (s *Store) RemoveURL(user snowflake.ID, name string, number int, sourceURL string) (Source, error) {
	if _, err := nameKey(name); err != nil {
		return Source{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sets, err := s.readLocked(user)
	if err != nil {
		return Source{}, err
	}
	key, exists := findSetKey(sets, name)
	if !exists {
		return Source{}, ErrNotFound
	}
	set := sets[key]

	index := -1
	if number > 0 {
		for i, candidate := range set.SourceNumbers {
			if candidate == number {
				index = i
				break
			}
		}
	} else if sourceURL != "" {
		for i, candidate := range set.URLs {
			if candidate == sourceURL {
				if index >= 0 {
					return Source{}, ErrSourceAmbiguous
				}
				index = i
			}
		}
	}
	if index < 0 {
		return Source{}, ErrSourceNotFound
	}
	removed := Source{Number: set.SourceNumbers[index], URL: set.URLs[index]}
	set.URLs = slices.Delete(set.URLs, index, index+1)
	set.SourceNumbers = slices.Delete(set.SourceNumbers, index, index+1)
	invalidateCache(&set)
	sets[key] = set
	if err := s.writeLocked(user, sets); err != nil {
		return Source{}, err
	}
	return removed, nil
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
		if !slices.Equal(set.URLs, *change.URLs) {
			set.URLs = cloneStrings(*change.URLs)
			set.SourceNumbers = allocateSourceNumbers(&set, len(set.URLs))
			invalidateCache(&set)
		}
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
	for key, set := range sets {
		if err := normalizeSourceMetadata(&set); err != nil {
			return nil, fmt.Errorf("invalid source metadata for playset %q: %w", set.Name, err)
		}
		sets[key] = set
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
	set.SourceNumbers = slices.Clone(set.SourceNumbers)
	set.Tracks = slices.Clone(set.Tracks)
	return set
}

func normalizeSourceMetadata(set *Set) error {
	if len(set.SourceNumbers) == 0 && set.NextSourceNumber == 0 {
		set.SourceNumbers = make([]int, len(set.URLs))
		for i := range set.URLs {
			set.SourceNumbers[i] = i + 1
		}
		set.NextSourceNumber = len(set.URLs) + 1
		return nil
	}
	if len(set.SourceNumbers) != len(set.URLs) {
		return ErrInvalidSources
	}
	last := 0
	for _, number := range set.SourceNumbers {
		if number <= last {
			return ErrInvalidSources
		}
		last = number
	}
	if set.NextSourceNumber <= last {
		return ErrInvalidSources
	}
	return nil
}

func allocateSourceNumbers(set *Set, count int) []int {
	numbers := make([]int, count)
	next := set.NextSourceNumber
	if next < 1 {
		next = 1
	}
	for i := range numbers {
		numbers[i] = next
		next++
	}
	set.NextSourceNumber = next
	return numbers
}

func invalidateCache(set *Set) {
	set.SourcesUpdatedAt = time.Now().UTC()
	set.Tracks = nil
	set.CachedAt = time.Time{}
}

func cloneStrings(values []string) []string {
	return slices.Clone(values)
}

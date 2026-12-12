package playset

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/disgoorg/snowflake/v2"
)

func TestStorePersistsPerUserAndReturnsSortedList(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "playsets")
	firstStore := New(dir)
	firstUser := snowflake.ID(1001)
	secondUser := snowflake.ID(1002)
	if err := firstStore.Register(firstUser, "Zeta", []string{"https://example.test/z"}, false); err != nil {
		t.Fatal(err)
	}
	if err := firstStore.Register(firstUser, "alpha", []string{"https://example.test/a"}, true); err != nil {
		t.Fatal(err)
	}
	if err := firstStore.Register(secondUser, "alpha", []string{"https://example.test/other"}, false); err != nil {
		t.Fatal(err)
	}

	reopened := New(dir)
	got, err := reopened.Get(firstUser, " ALPHA ")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "alpha" || !got.Shuffle || len(got.URLs) != 1 || got.URLs[0] != "https://example.test/a" {
		t.Fatalf("reopened playset = %+v", got)
	}
	listed, err := reopened.List(firstUser)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Name != "alpha" || listed[1].Name != "Zeta" {
		t.Fatalf("sorted playset list = %+v", listed)
	}
	if _, err := reopened.Get(secondUser, "alpha"); err != nil {
		t.Fatalf("another user's playset was not isolated: %v", err)
	}
	if _, err := reopened.Get(firstUser, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing set error = %v", err)
	}
}

func TestRegisterSerializesCaseInsensitiveDuplicateNames(t *testing.T) {
	store := New(t.TempDir())
	const callers = 20
	var wg sync.WaitGroup
	results := make(chan error, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "mix"
			if i%2 == 0 {
				name = "MIX"
			}
			results <- store.Register(1, name, []string{fmt.Sprintf("https://example.test/%d", i)}, false)
		}(i)
	}
	wg.Wait()
	close(results)

	registered, duplicates := 0, 0
	for err := range results {
		switch {
		case err == nil:
			registered++
		case errors.Is(err, ErrExists):
			duplicates++
		default:
			t.Fatalf("register error = %v", err)
		}
	}
	if registered != 1 || duplicates != callers-1 {
		t.Fatalf("registered=%d duplicates=%d", registered, duplicates)
	}
}

func TestEditInvalidatesOnlySourceCacheAndDeleteRemovesSet(t *testing.T) {
	store := New(t.TempDir())
	user := snowflake.ID(81)
	if err := store.Register(user, "mix", []string{"https://example.test/old"}, false); err != nil {
		t.Fatal(err)
	}
	firstRefresh := time.Now().UTC().Add(time.Minute)
	tracks := []audio.Track{{ID: "old", Title: "Old track"}}
	if err := store.SaveCache(user, "MIX", []string{"https://example.test/old"}, tracks, firstRefresh); err != nil {
		t.Fatal(err)
	}
	tracks[0].Title = "caller mutation"

	shuffle := true
	if err := store.Edit(user, "mix", Edit{Shuffle: &shuffle}); err != nil {
		t.Fatal(err)
	}
	set, err := store.Get(user, "mix")
	if err != nil {
		t.Fatal(err)
	}
	if !set.Shuffle || set.CachedAt != firstRefresh || set.Tracks[0].Title != "Old track" {
		t.Fatalf("settings-only edit discarded the cache: %+v", set)
	}

	renamed := " MiX Set "
	if err := store.Edit(user, "mix", Edit{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	set, err = store.Get(user, "mix set")
	if err != nil || set.Name != "MiX Set" || set.CachedAt != firstRefresh {
		t.Fatalf("rename changed cache or display name: %+v, %v", set, err)
	}

	urls := []string{"https://example.test/new"}
	if err := store.Edit(user, "MiX Set", Edit{URLs: &urls}); err != nil {
		t.Fatal(err)
	}
	set, err = store.Get(user, "mix set")
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Tracks) != 0 || !set.CachedAt.IsZero() || set.URLs[0] != urls[0] {
		t.Fatalf("source change retained a stale cache: %+v", set)
	}
	if err := store.Delete(user, "MIX SET"); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(user, "MiX Set"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing set error = %v", err)
	}
}

func TestSaveCacheRejectsChangedSourcesAndOlderRefresh(t *testing.T) {
	store := New(t.TempDir())
	user := snowflake.ID(82)
	urls := []string{"https://example.test/playlist"}
	if err := store.Register(user, "mix", urls, false); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(time.Minute)
	newerTracks := []audio.Track{{ID: "new", Title: "New snapshot"}}
	if err := store.SaveCache(user, "mix", urls, newerTracks, base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCache(user, "mix", []string{"https://example.test/changed"}, []audio.Track{{ID: "stale-url"}}, base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCache(user, "mix", urls, []audio.Track{{ID: "older"}}, base); err != nil {
		t.Fatal(err)
	}
	set, err := store.Get(user, "mix")
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Tracks) != 1 || set.Tracks[0].ID != "new" || !set.CachedAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("outdated refresh replaced latest snapshot: %+v", set)
	}
	listed, err := store.List(user)
	if err != nil || len(listed) != 1 || listed[0].CacheCount != 1 || len(listed[0].Tracks) != 0 {
		t.Fatalf("list should return cache counts without track details: %+v, %v", listed, err)
	}
}

func TestPlaysetNameValidationAndRenameCollision(t *testing.T) {
	store := New(t.TempDir())
	for _, invalid := range []string{"", "  ", strings.Repeat("x", 65)} {
		if err := store.Register(1, invalid, []string{"https://example.test"}, false); !errors.Is(err, ErrInvalidName) {
			t.Errorf("register invalid name error = %v", err)
		}
	}
	if err := store.Register(1, "first", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Register(1, "second", nil, false); err != nil {
		t.Fatal(err)
	}
	rename := " FIRST "
	if err := store.Edit(1, "second", Edit{Name: &rename}); !errors.Is(err, ErrExists) {
		t.Fatalf("rename collision error = %v", err)
	}
}

func TestCanonicalNameKeyCollisionNeverOverwritesExistingSet(t *testing.T) {
	store := New(t.TempDir())
	if err := store.Register(1, "i", []string{"https://example.test/original"}, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Register(1, "İ", []string{"https://example.test/replacement"}, false); !errors.Is(err, ErrExists) {
		t.Fatalf("canonical key collision error = %v", err)
	}
	set, err := store.Get(1, "i")
	if err != nil || set.URLs[0] != "https://example.test/original" {
		t.Fatalf("existing record was overwritten: %+v, %v", set, err)
	}
	rename := "İ"
	if err := store.Register(1, "other", []string{"https://example.test/other"}, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Edit(1, "other", Edit{Name: &rename}); !errors.Is(err, ErrExists) {
		t.Fatalf("rename canonical key collision error = %v", err)
	}
}

func TestOldRefreshCannotRestoreCacheAfterSourceChangeAndRevert(t *testing.T) {
	store := New(t.TempDir())
	user := snowflake.ID(83)
	source := "https://example.test/playlist"
	startedAt := time.Now().UTC()
	if err := store.Register(user, "mix", []string{source}, false); err != nil {
		t.Fatal(err)
	}
	replacement := []string{"https://example.test/other"}
	if err := store.Edit(user, "mix", Edit{URLs: &replacement}); err != nil {
		t.Fatal(err)
	}
	reverted := []string{source}
	if err := store.Edit(user, "mix", Edit{URLs: &reverted}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCache(user, "mix", reverted, []audio.Track{{ID: "stale"}}, startedAt); err != nil {
		t.Fatal(err)
	}
	set, err := store.Get(user, "mix")
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Tracks) != 0 {
		t.Fatalf("old refresh restored a stale cache: %+v", set.Tracks)
	}
}

func TestLegacySourcesGetStableNumbersAndNeverReuseRemovedNumbers(t *testing.T) {
	dir := t.TempDir()
	user := snowflake.ID(901)
	path := filepath.Join(dir, user.String()+".json")
	if err := os.WriteFile(path, []byte(`{"mix":{"name":"mix","urls":["https://example.test/one","https://example.test/two"],"shuffle":false}}`), 0600); err != nil {
		t.Fatal(err)
	}

	store := New(dir)
	set, err := store.Get(user, "mix")
	if err != nil {
		t.Fatal(err)
	}
	if got := set.Sources(); len(got) != 2 || got[0] != (Source{Number: 1, URL: "https://example.test/one"}) || got[1] != (Source{Number: 2, URL: "https://example.test/two"}) {
		t.Fatalf("legacy sources = %+v", got)
	}

	added, err := store.AddURL(user, "MIX", "https://example.test/three")
	if err != nil || added.Number != 3 {
		t.Fatalf("add after legacy migration = %+v, %v", added, err)
	}
	for _, number := range []int{1, 2, 3} {
		if _, err := store.RemoveURL(user, "mix", number, ""); err != nil {
			t.Fatalf("remove source %d: %v", number, err)
		}
	}
	added, err = store.AddURL(user, "mix", "https://example.test/four")
	if err != nil || added.Number != 4 {
		t.Fatalf("number was reused after removing all sources: %+v, %v", added, err)
	}

	reopened, err := New(dir).Get(user, "mix")
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Sources(); len(got) != 1 || got[0] != added {
		t.Fatalf("persisted sources = %+v, want %+v", got, added)
	}
}

func TestSourceMutationsAreUserScopedAndInvalidateCache(t *testing.T) {
	store := New(t.TempDir())
	firstUser, secondUser := snowflake.ID(902), snowflake.ID(903)
	url := "https://example.test/playlist"
	for _, user := range []snowflake.ID{firstUser, secondUser} {
		if err := store.Register(user, "mix", []string{url}, false); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveCache(user, "mix", []string{url}, []audio.Track{{ID: user.String()}}, time.Now().UTC().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	added, err := store.AddURL(firstUser, "mix", "https://example.test/second")
	if err != nil || added.Number != 2 {
		t.Fatalf("add source = %+v, %v", added, err)
	}
	first, err := store.Get(firstUser, "mix")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Tracks) != 0 || !first.CachedAt.IsZero() {
		t.Fatalf("add retained stale cache: %+v", first)
	}
	second, err := store.Get(secondUser, "mix")
	if err != nil || len(second.URLs) != 1 || len(second.Tracks) != 1 || second.URLs[0] != url {
		t.Fatalf("other user's set changed: %+v, %v", second, err)
	}

	if err := store.SaveCache(firstUser, "mix", first.URLs, []audio.Track{{ID: "fresh"}}, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RemoveURL(firstUser, "mix", 0, "https://example.test/second"); err != nil {
		t.Fatal(err)
	}
	first, err = store.Get(firstUser, "mix")
	if err != nil || len(first.Tracks) != 0 || !first.CachedAt.IsZero() || len(first.URLs) != 1 {
		t.Fatalf("remove did not invalidate cache: %+v, %v", first, err)
	}
}

func TestRemoveSourceByDuplicateURLRequiresNumber(t *testing.T) {
	store := New(t.TempDir())
	user := snowflake.ID(904)
	duplicate := "https://example.test/repeated"
	if err := store.Register(user, "mix", []string{duplicate, duplicate}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RemoveURL(user, "mix", 0, duplicate); !errors.Is(err, ErrSourceAmbiguous) {
		t.Fatalf("duplicate URL removal error = %v", err)
	}
	removed, err := store.RemoveURL(user, "mix", 2, duplicate)
	if err != nil || removed != (Source{Number: 2, URL: duplicate}) {
		t.Fatalf("remove duplicate by number = %+v, %v", removed, err)
	}
	if _, err := store.RemoveURL(user, "mix", 0, duplicate); err != nil {
		t.Fatalf("remaining duplicate should be unambiguous: %v", err)
	}
	if _, err := store.RemoveURL(user, "mix", 1, ""); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("missing number removal error = %v", err)
	}
}

func TestEditURLsPreservesNumbersWhenUnchangedAndAllocatesFreshNumbersWhenChanged(t *testing.T) {
	store := New(t.TempDir())
	user := snowflake.ID(905)
	urls := []string{"https://example.test/one", "https://example.test/two"}
	if err := store.Register(user, "mix", urls, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Edit(user, "mix", Edit{URLs: &urls}); err != nil {
		t.Fatal(err)
	}
	set, err := store.Get(user, "mix")
	if err != nil || set.Sources()[0].Number != 1 || set.Sources()[1].Number != 2 {
		t.Fatalf("unchanged URL edit changed source IDs: %+v, %v", set.Sources(), err)
	}
	changed := []string{"https://example.test/replacement"}
	if err := store.Edit(user, "mix", Edit{URLs: &changed}); err != nil {
		t.Fatal(err)
	}
	set, err = store.Get(user, "mix")
	if err != nil || len(set.Sources()) != 1 || set.Sources()[0].Number != 3 {
		t.Fatalf("changed URL edit did not allocate fresh ID: %+v, %v", set.Sources(), err)
	}
}

func TestLoadRejectsMalformedPersistedSourceNumbers(t *testing.T) {
	invalidRecords := []string{
		`{"mix":{"name":"mix","urls":["one","two"],"source_numbers":[1],"next_source_number":2}}`,
		`{"mix":{"name":"mix","urls":["one"],"source_numbers":[0],"next_source_number":2}}`,
		`{"mix":{"name":"mix","urls":["one","two"],"source_numbers":[1,1],"next_source_number":3}}`,
		`{"mix":{"name":"mix","urls":["one","two"],"source_numbers":[2,1],"next_source_number":3}}`,
		`{"mix":{"name":"mix","urls":["one"],"source_numbers":[1],"next_source_number":1}}`,
	}
	for i, record := range invalidRecords {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "906.json"), []byte(record), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := New(dir).Get(snowflake.ID(906), "mix"); !errors.Is(err, ErrInvalidSources) {
			t.Errorf("invalid source metadata case %d error = %v", i+1, err)
		}
	}
}

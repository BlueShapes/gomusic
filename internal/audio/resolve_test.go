package audio

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestUnlimitedPlaylistDoesNotPassPlaylistEnd(t *testing.T) {
	args := []string{"-J", "--flat-playlist", "--", "https://example.com/playlist"}
	downloader := YtDlp{MaxPlaylist: -1}
	if got := downloader.args(args...); !slices.Equal(got, args) {
		t.Fatalf("unlimited playlist arguments = %v", got)
	}
	downloader.MaxPlaylist = 800
	want := append([]string{"--playlist-end", "800"}, args...)
	if got := downloader.args(args...); !slices.Equal(got, want) {
		t.Fatalf("configured playlist arguments = %v, want %v", got, want)
	}
}

func TestTrackFromYtDlpMetadata(t *testing.T) {
	const metadata = `{
		"id":"stream", "title":"Title", "channel":"Channel",
		"url":"https://example.com/live", "ie_key":"TwitchStream", "live_status":"is_live"
	}`
	var i info
	if err := json.Unmarshal([]byte(metadata), &i); err != nil {
		t.Fatal(err)
	}
	track := i.track()
	if !track.Live || track.Source != "TwitchStream" || track.Uploader != "Channel" || track.URL != "https://example.com/live" {
		t.Fatalf("decoded track: %+v", track)
	}
	i.LiveStatus = "was_live"
	if i.track().Live {
		t.Fatal("recorded stream is marked live")
	}
}

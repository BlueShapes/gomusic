package bot

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/blueshapes/gomusic/internal/audio"
)

func TestYouTubeHealthRequiresRepeatedFailuresAndRecovers(t *testing.T) {
	unavailable := errors.New("could not download audio")
	var health youtubeHealth
	for _, check := range []struct {
		result  error
		changed bool
		status  discord.OnlineStatus
	}{
		{audio.ErrProbeBusy, false, ""},
		{nil, true, discord.OnlineStatusOnline},
		{unavailable, false, discord.OnlineStatusOnline},
		{nil, false, discord.OnlineStatusOnline},
		{unavailable, false, discord.OnlineStatusOnline},
		{audio.ErrProbeBusy, false, discord.OnlineStatusOnline},
		{unavailable, true, discord.OnlineStatusDND},
		{unavailable, false, discord.OnlineStatusDND},
		{audio.ErrProbeBusy, false, discord.OnlineStatusDND},
		{nil, true, discord.OnlineStatusOnline},
	} {
		if changed := health.observe(check.result); changed != check.changed || health.status != check.status {
			t.Fatalf("after %v, change = %v, status = %q; want %v, %q", check.result, changed, health.status, check.changed, check.status)
		}
	}
}

func TestCheckYouTubeFallsBackToADifferentSource(t *testing.T) {
	unavailable := errors.New("video unavailable")
	for _, tc := range []struct {
		name    string
		results []error
		want    error
	}{
		{"first source succeeds", []error{nil}, nil},
		{"second source succeeds", []error{unavailable, nil}, nil},
		{"both sources fail", []error{unavailable, unavailable}, unavailable},
		{"busy before any probe", []error{audio.ErrProbeBusy}, audio.ErrProbeBusy},
		{"interrupted fallback", []error{unavailable, audio.ErrProbeBusy}, audio.ErrProbeBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tried []string
			err := checkYouTube(t.Context(), func(_ context.Context, url string) error {
				if len(tried) >= len(tc.results) {
					t.Fatalf("unexpected extra probe of %s", url)
				}
				result := tc.results[len(tried)]
				tried = append(tried, url)
				return result
			})
			if !errors.Is(err, tc.want) || !slices.Equal(tried, youtubeProbeURLs[:len(tc.results)]) {
				t.Fatalf("check error = %v, tried = %v; want %v from %d sources", err, tried, tc.want, len(tc.results))
			}
		})
	}
}

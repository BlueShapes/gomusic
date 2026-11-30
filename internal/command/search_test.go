package command

import (
	"testing"

	"github.com/disgoorg/snowflake/v2"
)

func TestClaimPendingRequiresOwnerAndGuild(t *testing.T) {
	const (
		guildID snowflake.ID = 101
		userID  snowflake.ID = 202
	)
	p := &pendingPlay{guildID: guildID, userID: userID}
	token := storePending(p)
	t.Cleanup(func() {
		pendingMu.Lock()
		delete(pending, token)
		pendingMu.Unlock()
	})

	got, ok := getPending(token)
	if !ok || got != p {
		t.Fatal("stored selection was not available")
	}
	if claimPending(token, got, guildID, userID+1) {
		t.Fatal("another user claimed the selection")
	}
	if claimPending(token, got, guildID+1, userID) {
		t.Fatal("another guild claimed the selection")
	}
	if _, ok := getPending(token); !ok {
		t.Fatal("unauthorized claim consumed the selection")
	}
	if !claimPending(token, got, guildID, userID) {
		t.Fatal("owner could not claim the selection")
	}
	if claimPending(token, got, guildID, userID) {
		t.Fatal("selection was claimed more than once")
	}
}

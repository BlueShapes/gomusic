package bot

import (
	"testing"

	"github.com/disgoorg/snowflake/v2"
)

func TestActiveVoiceChannelTakesPrecedenceOverReservation(t *testing.T) {
	const old, current snowflake.ID = 1, 2
	active := current
	if matchesChannel(&active, old, old) || !matchesChannel(&active, old, current) {
		t.Fatal("stale reservation authorized voice operation in the old channel")
	}
	if !matchesChannel(nil, old, old) {
		t.Fatal("preparing playback should use the reservation until a channel connects")
	}
}

func TestOwnLeaveAcknowledgementReleasesPendingGate(t *testing.T) {
	const guildID snowflake.ID = 1
	const oldChannel snowflake.ID = 2
	b := &Bot{voiceOps: make(map[snowflake.ID]*guildVoiceOp)}
	op := b.voiceOp(guildID)
	ack := make(chan struct{})
	op.channelID = oldChannel
	op.disconnectAck = ack
	op.disconnectInitiated = true

	b.handleOwnVoiceState(guildID, nil, nil)

	select {
	case <-ack:
	default:
		t.Fatal("owned leave did not release the join gate")
	}
	if op.disconnectAck != nil || op.disconnectInitiated || op.channelID != 0 {
		t.Fatal("owned leave retained obsolete connection state")
	}
}

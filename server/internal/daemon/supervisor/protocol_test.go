package supervisor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestEnvelopeValidationRejectsWrongProtocolAndReplayedEpoch(t *testing.T) {
	t.Parallel()

	t.Run("wrong protocol version", func(t *testing.T) {
		env := Envelope{
			ProtocolVersion: ProtocolVersion + 1,
			Type:            MsgPrepared,
			GenerationID:    "gen-1",
			Epoch:           1,
			Seq:             1,
		}
		err := env.Validate("gen-1", 0, 0)
		if !errors.Is(err, ErrProtocolMismatch) {
			t.Fatalf("expected ErrProtocolMismatch, got %v", err)
		}
	})

	t.Run("zero protocol version", func(t *testing.T) {
		env := Envelope{
			ProtocolVersion: 0,
			Type:            MsgPrepared,
			GenerationID:    "gen-1",
			Epoch:           1,
			Seq:             1,
		}
		err := env.Validate("gen-1", 0, 0)
		if !errors.Is(err, ErrProtocolMismatch) {
			t.Fatalf("expected ErrProtocolMismatch, got %v", err)
		}
	})

	t.Run("generation mismatch", func(t *testing.T) {
		env := Envelope{
			ProtocolVersion: ProtocolVersion,
			Type:            MsgActivate,
			GenerationID:    "gen-other",
			Epoch:           1,
			Seq:             1,
		}
		err := env.Validate("gen-1", 1, 0)
		if !errors.Is(err, ErrGenerationMismatch) {
			t.Fatalf("expected ErrGenerationMismatch, got %v", err)
		}
	})

	t.Run("replayed sequence", func(t *testing.T) {
		env := Envelope{
			ProtocolVersion: ProtocolVersion,
			Type:            MsgActiveAck,
			GenerationID:    "gen-1",
			Epoch:           1,
			Seq:             2,
		}
		err := env.Validate("gen-1", 1, 2)
		if !errors.Is(err, ErrStaleSequence) {
			t.Fatalf("expected ErrStaleSequence, got %v", err)
		}
	})

	t.Run("stale epoch", func(t *testing.T) {
		env := Envelope{
			ProtocolVersion: ProtocolVersion,
			Type:            MsgActivate,
			GenerationID:    "gen-1",
			Epoch:           1,
			Seq:             2,
		}
		err := env.Validate("gen-1", 2, 1)
		if !errors.Is(err, ErrReplayedEpoch) {
			t.Fatalf("expected ErrReplayedEpoch, got %v", err)
		}
	})
}

func TestEpochTrackerRejectsReplayedAndZeroEpochs(t *testing.T) {
	t.Parallel()

	var tracker EpochTracker
	if err := tracker.ValidateGrant(0); !errors.Is(err, ErrReplayedEpoch) {
		t.Fatalf("epoch 0: expected ErrReplayedEpoch, got %v", err)
	}
	if err := tracker.ValidateGrant(1); err != nil {
		t.Fatalf("epoch 1: unexpected error %v", err)
	}
	if err := tracker.ValidateGrant(1); !errors.Is(err, ErrReplayedEpoch) {
		t.Fatalf("replayed epoch 1: expected ErrReplayedEpoch, got %v", err)
	}
	if err := tracker.ValidateGrant(0); !errors.Is(err, ErrReplayedEpoch) {
		t.Fatalf("lower epoch 0: expected ErrReplayedEpoch, got %v", err)
	}
	if err := tracker.ValidateGrant(2); err != nil {
		t.Fatalf("epoch 2: unexpected error %v", err)
	}
	if got := tracker.Current(); got != 2 {
		t.Fatalf("current epoch = %d, want 2", got)
	}
}

func TestFrameCodecRejectsOversizedFrame(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], MaxFrameBytes+1)
	buf.Write(hdr[:])

	if _, err := ReadEnvelope(&buf); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge, got %v", err)
	}
}

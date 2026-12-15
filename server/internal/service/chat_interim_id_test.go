package service

import (
	"encoding/binary"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

// The web chat list reads an interim row's block seq from the first 8 hex
// digits of its id and recognises it by version nibble 8
// (packages/views/chat/lib/interim-messages.ts). Pin that layout.
func TestChatInterimMessageIDLayout(t *testing.T) {
	task := pgtype.UUID{Bytes: [16]byte{1, 2, 3}, Valid: true}
	for _, seq := range []int32{0, 3, 239, 70000} {
		id := chatInterimMessageID(task, seq).Bytes
		if got := binary.BigEndian.Uint32(id[:4]); got != uint32(seq) {
			t.Errorf("seq %d: id prefix = %d", seq, got)
		}
		if id[6]>>4 != 8 {
			t.Errorf("seq %d: version nibble = %d, want 8", seq, id[6]>>4)
		}
	}
}

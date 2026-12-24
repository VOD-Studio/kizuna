package sqlite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

// TestTransfersAndSubmitReassignment 验证两个方向的移交记录互相独立、到期筛选与清理，以及提交队列改投后立即到期。
func TestTransfersAndSubmitReassignment(t *testing.T) {
	db, _ := openTest(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	must(t, db.Update(ctx, func(tx store.Tx) error {
		for _, r := range []store.Room{
			{ID: "1@a", Role: store.RoleMirror, OwnerDomain: "b", Kind: "group", State: store.RoomActive, LastSeq: 9},
			{ID: "2@b", Role: store.RoleMirror, OwnerDomain: "b", Kind: "group", State: store.RoomActive},
		} {
			if err := tx.InsertRoom(ctx, r); err != nil {
				return err
			}
		}
		if _, err := tx.GetTransfer(ctx, "1@a", store.TransferOut); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("missing transfer err = %v", err)
		}
		out := store.Transfer{RoomID: "1@a", Direction: store.TransferOut, Peer: "b", Target: "u@b", Actor: "o@a", State: store.TransferPreparing, CreatedAt: now, UpdatedAt: now}
		in := store.Transfer{RoomID: "1@a", Direction: store.TransferIn, Peer: "b", Target: "o@a", Servers: []string{"a", "c"}, State: store.TransferImporting,
			Cursor: 4, NextAttemptAt: now.Add(time.Minute), CreatedAt: now, UpdatedAt: now.Add(-time.Hour)}
		for _, tr := range []store.Transfer{out, in} {
			if err := tx.UpsertTransfer(ctx, tr); err != nil {
				return err
			}
		}
		if got, err := tx.GetTransfer(ctx, "1@a", store.TransferIn); err != nil || got.Cursor != 4 || !slices.Equal(got.Servers, in.Servers) || !got.NextAttemptAt.Equal(in.NextAttemptAt) {
			t.Errorf("inbound transfer = %+v, %v", got, err)
		}
		if due, err := tx.ListDueTransfers(ctx, now); err != nil || len(due) != 1 || due[0].Direction != store.TransferOut {
			t.Errorf("due transfers = %+v, %v", due, err)
		}
		out.State = store.TransferCommitted
		if err := tx.UpsertTransfer(ctx, out); err != nil {
			return err
		}
		if err := tx.DeleteStaleInboundTransfers(ctx, now); err != nil {
			return err
		}
		if all, err := tx.ListTransfers(ctx); err != nil || len(all) != 1 || all[0].State != store.TransferCommitted {
			t.Errorf("transfers after purge = %+v, %v", all, err)
		}

		for i, room := range []string{"1@a", "1@a", "2@b"} {
			if err := tx.EnqueueSubmit(ctx, store.SubmitItem{EventID: fmt.Sprintf("%d@a", i), Owner: "b", RoomID: room, Body: []byte(`{}`), NextAttemptAt: now.Add(time.Hour)}); err != nil {
				return err
			}
		}
		if n, err := tx.ReassignSubmits(ctx, "1@a", "c"); err != nil || n != 2 {
			t.Errorf("reassigned = %d, %v", n, err)
		}
		if items, err := tx.ListDueSubmits(ctx, "c", now, 10); err != nil || len(items) != 2 || items[0].EventID != "0@a" || items[1].EventID != "1@a" {
			t.Errorf("due submits of the new owner = %+v, %v", items, err)
		}

		for seq := int64(1); seq <= 3; seq++ {
			if _, err := tx.InsertEvent(ctx, store.Event{RoomID: "1@a", Seq: seq, ID: fmt.Sprintf("e%d@a", seq), Sender: "u@a", Type: "x", Body: []byte(`{}`), Invalid: seq == 2}, now); err != nil {
				return err
			}
		}
		if valid, invalid, err := tx.CountEvents(ctx, "1@a", 2); err != nil || valid != 1 || invalid != 1 {
			t.Errorf("CountEvents = %d valid, %d invalid, %v", valid, invalid, err)
		}
		return nil
	}))
}

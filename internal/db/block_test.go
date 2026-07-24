package db

import (
	"context"
	"math/rand"
	"testing"
)

// blockOps bundles the three-method surface of one block table so the shared
// behaviors (idempotent insert, ownership-scoped delete, stable ordered list)
// can be exercised uniformly across block_sender/block_domain/block_receiver.
type blockOps struct {
	name   string
	table  string
	insert func(ctx context.Context, larkID, target string) error
	del    func(ctx context.Context, larkID, target string) (bool, error)
	list   func(ctx context.Context, larkID string) ([]string, error)
}

func allBlockOps(d *DB) []blockOps {
	return []blockOps{
		{"sender", "block_sender", d.InsertBlockSender, d.DeleteBlockSenderOwned, d.SelectUserBlockSender},
		{"domain", "block_domain", d.InsertBlockDomain, d.DeleteBlockDomainOwned, d.SelectUserBlockDomain},
		{"receiver", "block_receiver", d.InsertBlockReceiver, d.DeleteBlockReceiverOwned, d.SelectUserBlockReceiver},
	}
}

func TestInsertBlockIdempotent(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	for _, op := range allBlockOps(d) {
		t.Run(op.name, func(t *testing.T) {
			const (
				larkID = "ou_blocker"
				target = "spam@evil.example.com"
			)
			if err := op.insert(ctx, larkID, target); err != nil {
				t.Fatalf("first insert: %v", err)
			}
			// Repeating the block is idempotent: no duplicate row, no error.
			if err := op.insert(ctx, larkID, target); err != nil {
				t.Fatalf("second insert (idempotent): %v", err)
			}
			if got := countRows(t, d, op.table); got != 1 {
				t.Errorf("%s count = %d, want 1 (ON CONFLICT DO NOTHING created a duplicate)", op.table, got)
			}
		})
	}
}

func TestDeleteBlockOwnershipScoped(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	for _, op := range allBlockOps(d) {
		t.Run(op.name, func(t *testing.T) {
			const (
				owner  = "ou_owner"
				other  = "ou_other"
				target = "x@evil.example.com"
			)
			if err := op.insert(ctx, owner, target); err != nil {
				t.Fatalf("insert: %v", err)
			}
			// Another user cannot delete the owner's block entry.
			deleted, err := op.del(ctx, other, target)
			if err != nil {
				t.Fatalf("delete by other: %v", err)
			}
			if deleted {
				t.Errorf("delete by other returned deleted=true; ownership scope violated")
			}
			if got := countRows(t, d, op.table); got != 1 {
				t.Errorf("%s count after non-owner delete = %d, want 1", op.table, got)
			}
			// The owner can delete it.
			deleted, err = op.del(ctx, owner, target)
			if err != nil {
				t.Fatalf("delete by owner: %v", err)
			}
			if !deleted {
				t.Errorf("delete by owner returned deleted=false; want true")
			}
			if got := countRows(t, d, op.table); got != 0 {
				t.Errorf("%s count after owner delete = %d, want 0", op.table, got)
			}
		})
	}
}

func TestSelectUserBlockStableOrderAndScope(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	for _, op := range allBlockOps(d) {
		t.Run(op.name, func(t *testing.T) {
			const owner = "ou_owner"
			for _, tgt := range []string{"gamma@x.com", "alpha@x.com", "beta@x.com"} {
				if err := op.insert(ctx, owner, tgt); err != nil {
					t.Fatalf("insert %s: %v", tgt, err)
				}
			}
			// An entry owned by another user must not appear.
			if err := op.insert(ctx, "ou_stranger", "zzz@x.com"); err != nil {
				t.Fatalf("insert stranger: %v", err)
			}
			got, err := op.list(ctx, owner)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			want := []string{"alpha@x.com", "beta@x.com", "gamma@x.com"}
			if !sameStrings(got, want) {
				t.Errorf("list = %v, want %v (stable ascending order)", got, want)
			}
		})
	}
}

// TestBlockTargetsAreIndependentPerUserAndTable confirms the composite
// PRIMARY KEY(lark_id, target): the same target blocked by two different users
// yields two rows, and a write to one block table never leaks into another.
func TestBlockTargetsAreIndependentPerUserAndTable(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const target = "dup@x.com"
	if err := d.InsertBlockSender(ctx, "ou_1", target); err != nil {
		t.Fatalf("insert ou_1: %v", err)
	}
	if err := d.InsertBlockSender(ctx, "ou_2", target); err != nil {
		t.Fatalf("insert ou_2: %v", err)
	}
	if got := countRows(t, d, "block_sender"); got != 2 {
		t.Errorf("block_sender count = %d, want 2 (distinct users, same target)", got)
	}
	if got := countRows(t, d, "block_domain"); got != 0 {
		t.Errorf("block_domain count = %d, want 0 (writes must not cross tables)", got)
	}
	if got := countRows(t, d, "block_receiver"); got != 0 {
		t.Errorf("block_receiver count = %d, want 0 (writes must not cross tables)", got)
	}
}

// TestBlockHelpersRejectUnknownTable verifies the allowlist guard in the shared
// block helpers rejects any table not in blockTables, closing the identifier
// interpolation as an injection vector (requirement 6.3/11.6 hardening).
func TestBlockHelpersRejectUnknownTable(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	if err := d.insertBlock(ctx, "block_sender; DROP TABLE domain_user", "ou_x", "t"); err == nil {
		t.Error("insertBlock accepted an unknown table name; want error")
	}
	if _, err := d.deleteBlockOwned(ctx, "not_a_table", "ou_x", "t"); err == nil {
		t.Error("deleteBlockOwned accepted an unknown table name; want error")
	}
	if _, err := d.selectUserBlock(ctx, "sqlite_master", "ou_x"); err == nil {
		t.Error("selectUserBlock accepted an unknown table name; want error")
	}
}

// TestBlockCRUDProperty randomizes inserts/deletes across users and targets on a
// randomly chosen block table and checks the DB matches an in-memory model:
// idempotent inserts never duplicate, ownership-scoped deletes report and affect
// only the owner's row, and listings are sorted and correctly scoped per user.
func TestBlockCRUDProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	users := []string{"ou_a", "ou_b", "ou_c"}
	targets := []string{"t1", "t2", "t3", "t4"}

	for iter := 0; iter < 60; iter++ {
		d := newTestDB(t)
		ctx := context.Background()
		op := allBlockOps(d)[rng.Intn(3)]

		model := map[string]map[string]struct{}{} // user -> set of blocked targets

		for i := 0; i < rng.Intn(30); i++ {
			user := users[rng.Intn(len(users))]
			tgt := targets[rng.Intn(len(targets))]

			if rng.Intn(3) == 0 {
				deleted, err := op.del(ctx, user, tgt)
				if err != nil {
					t.Fatalf("iter %d [%s]: del: %v", iter, op.name, err)
				}
				_, had := model[user][tgt]
				if deleted != had {
					t.Fatalf("iter %d [%s]: del(%s,%s) reported %v, model had=%v", iter, op.name, user, tgt, deleted, had)
				}
				delete(model[user], tgt)
			} else {
				if err := op.insert(ctx, user, tgt); err != nil {
					t.Fatalf("iter %d [%s]: insert: %v", iter, op.name, err)
				}
				if model[user] == nil {
					model[user] = map[string]struct{}{}
				}
				model[user][tgt] = struct{}{}
			}
		}

		for _, user := range users {
			want := setToSortedSlice(model[user])
			got, err := op.list(ctx, user)
			if err != nil {
				t.Fatalf("iter %d [%s]: list(%s): %v", iter, op.name, user, err)
			}
			if !sameStrings(got, want) {
				t.Fatalf("iter %d [%s]: list(%s) = %v, want %v", iter, op.name, user, got, want)
			}
		}
		_ = d.Close()
	}
}

package csi

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// racing runs between before, once, before the Txn of the first write that holds a Put.
type racing struct {
	*stateCluster
	between func()
}

func (r *racing) Txn(ctx context.Context, pool core.PoolID, t *meta.Txn) (meta.Result, error) {
	if r.between != nil && len(t.Ops) > 1 {
		b := r.between
		r.between = nil
		b()
	}
	return r.stateCluster.Txn(ctx, pool, t)
}

// Two resizes race: the one that reads first writes after the other grew the volume further, and
// the volume keeps the larger size; a resize racing a delete finds no volume.
func TestGrowRacingAGrowOrADelete(t *testing.T) {
	c, cl := newController(t)
	ctx := context.Background()
	if _, err := create(c, "pvc-a", 1<<30, nil); err != nil {
		t.Fatal(err)
	}
	r := &racing{stateCluster: cl}
	r.between = func() {
		if size, err := Grow(ctx, cl, 1, 3<<30); err != nil || size != 3<<30 {
			t.Fatalf("the racing grow answered %d, %v", size, err)
		}
	}
	if size, err := Grow(ctx, r, 1, 2<<30); err != nil || size != 3<<30 {
		t.Fatalf("the grow that lost the race answered %d, %v, want 3 GiB", size, err)
	}
	if rec, ok, err := c.read(ctx, 1); err != nil || !ok || rec.Size != 3<<30 {
		t.Fatalf("the record after the race is %+v, %t, %v", rec, ok, err)
	}
	r.between = func() {
		if _, err := c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: "1"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Grow(ctx, r, 1, 4<<30); status.Code(err) != codes.NotFound {
		t.Fatalf("a grow racing a delete answered %v, want NotFound", err)
	}
}

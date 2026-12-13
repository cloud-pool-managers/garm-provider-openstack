package client

import (
	"context"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallEditor walks a hive that never answers: it returns only when its
// context is done, and records the deadline it was given.
type stallEditor struct {
	deadline time.Time
	hasDL    bool
}

func (e *stallEditor) Edit(ctx context.Context, _ ReadWriterAt, _ int64, _ string) error {
	e.deadline, e.hasDL = ctx.Deadline()
	<-ctx.Done()
	return ctx.Err()
}

func TestOfflineEditHasADeadline(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, _, op := offlineFixture(f)
	st := &stallEditor{}
	spec.Editor = st
	spec.EditTimeout = 50 * time.Millisecond

	start := time.Now()
	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(),
		servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.False(t, op.disk.writeSeen, "a blocked edit must leave nothing written")
	assert.False(t, op.disk.synced)
	assert.True(t, op.disk.closed)
	log := f.log()
	assert.Contains(t, log, "detach", "the volume is detached and discarded")
	assert.NotContains(t, log, "create-server")
}

func TestOfflineEditDefaultBound(t *testing.T) {
	assert.Equal(t, DefaultEditTimeout, (&OfflineSpec{}).editBound())
	assert.Equal(t, 7*time.Second, (&OfflineSpec{EditTimeout: 7 * time.Second}).editBound())
	assert.Equal(t, DefaultEditTimeout, (&OfflineSpec{EditTimeout: -1}).editBound())
	assert.GreaterOrEqual(t, DefaultEditTimeout, time.Minute, "a real SYSTEM hive must pass comfortably")

	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, ed, _ := offlineFixture(f)
	var dl time.Duration
	spec.Editor = deadlineSpy{inner: ed, dl: &dl}
	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(),
		servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.NoError(t, err)
	assert.Greater(t, dl, DefaultEditTimeout-time.Minute)
	assert.LessOrEqual(t, dl, DefaultEditTimeout)
}

type deadlineSpy struct {
	inner Editor
	dl    *time.Duration
}

func (s deadlineSpy) Edit(ctx context.Context, dev ReadWriterAt, size int64, name string) error {
	if d, ok := ctx.Deadline(); ok {
		*s.dl = time.Until(d)
	}
	return s.inner.Edit(ctx, dev, size, name)
}

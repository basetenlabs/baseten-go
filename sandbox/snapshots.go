package sandbox

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/basetenlabs/baseten-go/client/managementapi"
)

// SnapshotStatus is the status of a snapshot. Only a [SnapshotStatusReady]
// snapshot can be forked or restored. Other values may be added, so do not
// treat the constants as exhaustive.
type SnapshotStatus string

// Values for SnapshotStatus.
const (
	SnapshotStatusPending SnapshotStatus = "PENDING"
	SnapshotStatusReady   SnapshotStatus = "READY"
	SnapshotStatusFailed  SnapshotStatus = "FAILED"
)

// SnapshotInfo is a snapshot's record. A snapshot holds a sandbox's memory
// and filesystem. It belongs to the team and outlives the sandbox it was
// taken from.
type SnapshotInfo struct {
	// ID is the snapshot's identifier, unique in the team.
	ID string

	// Name is the snapshot's name, unique among the snapshots of its sandbox.
	Name string

	// SandboxName is the name of the sandbox the snapshot was taken from.
	SandboxName string

	// SandboxDeleted is whether the sandbox the snapshot was taken from has
	// since been deleted. The snapshot can still be forked.
	SandboxDeleted bool

	// Status is the snapshot's status.
	Status SnapshotStatus

	// Region is where the snapshot is stored. Sandboxes forked from it run
	// there.
	Region string

	// Image is the image the snapshot's sandbox ran.
	Image string

	// Memory is the memory of the snapshot's sandbox, in megabytes.
	Memory int

	// CreatedAt is when the snapshot was taken.
	CreatedAt time.Time

	// CreatedBy is who took the snapshot.
	CreatedBy string
}

// SnapshotClient works with the team's sandbox snapshots, whichever sandbox
// they were taken from. Take one with [SandboxSnapshotService.Create], and
// start a new sandbox from one with [Client.Fork]. Get it from
// [Client.Snapshots].
type SnapshotClient struct {
	client *Client
}

// Snapshots works with the team's sandbox snapshots.
func (c *Client) Snapshots() *SnapshotClient {
	return c.snapshots
}

// SnapshotGetInfoOptions are the options for [SnapshotClient.GetInfo].
type SnapshotGetInfoOptions struct {
	// ID is the snapshot's identifier. Required.
	ID string
}

// GetInfo gets a snapshot's record.
func (c *SnapshotClient) GetInfo(ctx context.Context, opts SnapshotGetInfoOptions) (*SnapshotInfo, error) {
	if opts.ID == "" {
		return nil, errors.New("ID is required")
	}
	snapshot, err := c.client.api.GetSandboxSnapshot(ctx, opts.ID, managementapi.GetSandboxSnapshotParams{TeamId: c.client.teamID()})
	if err != nil {
		return nil, controlPlaneError(err)
	}
	info := snapshotInfoFromAPI(snapshot)
	return &info, nil
}

// SnapshotListOptions are the options for [SnapshotClient.List].
type SnapshotListOptions struct {
	// PageSize is how many snapshots each underlying request fetches. Zero
	// uses the server's default.
	PageSize int
}

// List lists the team's snapshots, newest first, including those whose
// sandbox was deleted, fetching further pages as iteration reaches them. An
// error is yielded as the second value and ends the iteration.
func (c *SnapshotClient) List(ctx context.Context, opts SnapshotListOptions) iter.Seq2[*SnapshotInfo, error] {
	return func(yield func(*SnapshotInfo, error) bool) {
		params := managementapi.ListSandboxSnapshotsParams{
			TeamId: c.client.teamID(),
			Limit:  optional(opts.PageSize),
		}
		paginate(yield, "snapshot list", func(cursor *string) ([]managementapi.SandboxSnapshot, managementapi.SandboxApiPagination, error) {
			params.Cursor = cursor
			page, err := c.client.api.ListSandboxSnapshots(ctx, params)
			if err != nil {
				return nil, managementapi.SandboxApiPagination{}, err
			}
			return page.Items, page.Pagination, nil
		}, snapshotInfoResultFromAPI)
	}
}

// SnapshotDeleteOptions are the options for [SnapshotClient.Delete].
type SnapshotDeleteOptions struct {
	// ID is the snapshot's identifier. Required.
	ID string
}

// Delete deletes a snapshot. Sandboxes already forked from it keep running.
func (c *SnapshotClient) Delete(ctx context.Context, opts SnapshotDeleteOptions) error {
	if opts.ID == "" {
		return errors.New("ID is required")
	}
	if _, err := c.client.api.DeleteSandboxSnapshot(ctx, opts.ID, managementapi.DeleteSandboxSnapshotParams{TeamId: c.client.teamID()}); err != nil {
		return controlPlaneError(err)
	}
	return nil
}

// SandboxSnapshotService takes and restores snapshots of a sandbox's memory
// and filesystem. Get it from [Sandbox.Snapshots]. A snapshot belongs to the
// team and outlives the sandbox: [Client.Snapshots] reads and deletes any of
// the team's, and [Client.Fork] starts a new sandbox from one. Snapshots need
// the sandbox's name, so every call fails on a Sandbox from
// [Client.SandboxFromURL].
type SandboxSnapshotService struct {
	sandbox *Sandbox
}

// SandboxSnapshotCreateOptions are the options for
// [SandboxSnapshotService.Create].
type SandboxSnapshotCreateOptions struct {
	// Name is the snapshot's name, unique among the sandbox's snapshots:
	// lowercase letters, digits, and hyphens, starting and ending with a
	// letter or digit, at most 63 characters. Empty names it after its ID.
	Name string
}

// Create captures the sandbox's current memory and filesystem as a snapshot.
// The sandbox keeps running unchanged. The snapshot is usually still
// [SnapshotStatusPending]; [SnapshotClient.GetInfo] shows when it is ready. A
// team holds at most 20 snapshots and a sandbox at most 5. A sandbox that
// mounts a persistent volume cannot be snapshotted, and the server answers
// 409.
func (s *SandboxSnapshotService) Create(ctx context.Context, opts SandboxSnapshotCreateOptions) (*SnapshotInfo, error) {
	if err := s.sandbox.checkName("snapshots"); err != nil {
		return nil, err
	}
	c := s.sandbox.client
	created, err := c.api.CreateSandboxInstanceSnapshot(ctx, s.sandbox.name, managementapi.CreateSandboxInstanceSnapshotParams{TeamId: c.teamID()}, managementapi.CreateSandboxSnapshotRequest{
		Name: optional(opts.Name),
	})
	if err != nil {
		return nil, controlPlaneError(err)
	}
	info := snapshotInfoFromAPI(created)
	return &info, nil
}

// SandboxSnapshotListOptions are the options for [SandboxSnapshotService.List].
type SandboxSnapshotListOptions struct{}

// List returns the snapshots taken from the sandbox. A sandbox holds at most
// 5, so one request returns them all. Snapshots of a deleted sandbox are
// listed by [SnapshotClient.List] only.
func (s *SandboxSnapshotService) List(ctx context.Context, opts SandboxSnapshotListOptions) ([]SnapshotInfo, error) {
	if err := s.sandbox.checkName("snapshots"); err != nil {
		return nil, err
	}
	c := s.sandbox.client
	// The endpoint takes no cursor and always answers one whole page.
	page, err := c.api.ListSandboxInstanceSnapshots(ctx, s.sandbox.name, managementapi.ListSandboxInstanceSnapshotsParams{TeamId: c.teamID()})
	if err != nil {
		return nil, controlPlaneError(err)
	}
	snapshots := make([]SnapshotInfo, 0, len(page.Items))
	for i := range page.Items {
		snapshots = append(snapshots, snapshotInfoFromAPI(&page.Items[i]))
	}
	return snapshots, nil
}

// SandboxSnapshotDeleteOptions are the options for
// [SandboxSnapshotService.Delete].
type SandboxSnapshotDeleteOptions struct {
	// ID is the snapshot's identifier, or its name among the sandbox's
	// snapshots. Required.
	ID string
}

// Delete deletes one of the sandbox's snapshots for the whole team, as
// [SnapshotClient.Delete] does, but also by name. Sandboxes already forked
// from it keep running.
func (s *SandboxSnapshotService) Delete(ctx context.Context, opts SandboxSnapshotDeleteOptions) error {
	if err := s.sandbox.checkName("snapshots"); err != nil {
		return err
	}
	if opts.ID == "" {
		return errors.New("ID is required")
	}
	c := s.sandbox.client
	if _, err := c.api.DeleteSandboxInstanceSnapshot(ctx, s.sandbox.name, opts.ID, managementapi.DeleteSandboxInstanceSnapshotParams{TeamId: c.teamID()}); err != nil {
		return controlPlaneError(err)
	}
	return nil
}

// SandboxSnapshotRestoreOptions are the options for
// [SandboxSnapshotService.Restore].
type SandboxSnapshotRestoreOptions struct {
	// ID is the snapshot's identifier, or its name among the sandbox's
	// snapshots. A snapshot of another sandbox of the team, taken in the same
	// region, can be restored by its identifier. Required.
	ID string
}

// Restore puts the sandbox back in the state a snapshot holds, in place. The
// sandbox keeps its name, URL, and previews, and loses everything it did since
// the snapshot was taken. A stopped or archived sandbox cannot be restored,
// and the server answers 409. Restore returns the snapshot restored from,
// also when it was given by name, once the restore is requested, so check the
// sandbox's status before using it. To start a new sandbox from
// a snapshot instead, use [Client.Fork].
func (s *SandboxSnapshotService) Restore(ctx context.Context, opts SandboxSnapshotRestoreOptions) (*SnapshotInfo, error) {
	if err := s.sandbox.checkName("snapshots"); err != nil {
		return nil, err
	}
	if opts.ID == "" {
		return nil, errors.New("ID is required")
	}
	c := s.sandbox.client
	restored, err := c.api.RestoreSandboxInstanceSnapshot(ctx, s.sandbox.name, opts.ID, managementapi.RestoreSandboxInstanceSnapshotParams{TeamId: c.teamID()})
	if err != nil {
		return nil, controlPlaneError(err)
	}
	info := snapshotInfoFromAPI(restored)
	return &info, nil
}

func snapshotInfoResultFromAPI(snapshot *managementapi.SandboxSnapshot) (SnapshotInfo, error) {
	return snapshotInfoFromAPI(snapshot), nil
}

func snapshotInfoFromAPI(snapshot *managementapi.SandboxSnapshot) SnapshotInfo {
	return SnapshotInfo{
		ID:             snapshot.Id,
		Name:           snapshot.Name,
		SandboxName:    deref(snapshot.SandboxName),
		SandboxDeleted: deref(snapshot.SandboxDeleted),
		Status:         SnapshotStatus(snapshot.Status),
		Region:         deref(snapshot.Region),
		Image:          deref(snapshot.Image),
		Memory:         deref(snapshot.Memory),
		CreatedAt:      deref(snapshot.CreatedAt),
		CreatedBy:      deref(snapshot.CreatedBy),
	}
}

package sandbox

import (
	"strings"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/internal/require"
)

const snapshotRecord = `{"id":"snap-1","name":"before","sandbox_name":"sb","sandbox_deleted":false,"status":"READY",` +
	`"region":"us-was-1","image":"baseten/base-image:latest","memory":4096,"created_at":"2026-12-01T12:00:00Z","created_by":"me"}`

func snapshotClient(t *testing.T, cp *controlPlane) *SnapshotClient {
	t.Helper()
	return cp.client(t, ClientOptions{TeamID: "team-1"}).Snapshots()
}

func sandboxSnapshots(t *testing.T, cp *controlPlane) *SandboxSnapshotService {
	t.Helper()
	return cp.client(t, ClientOptions{TeamID: "team-1"}).newSandbox("sb", "https://sb.example").Snapshots()
}

func requireSnapshotRecord(t *testing.T, info *SnapshotInfo) {
	t.Helper()
	require.Equal(t, "snap-1", info.ID)
	require.Equal(t, "before", info.Name)
	require.Equal(t, "sb", info.SandboxName)
	require.False(t, info.SandboxDeleted, "sandbox not deleted")
	require.Equal(t, SnapshotStatusReady, info.Status)
	require.Equal(t, "us-was-1", info.Region)
	require.Equal(t, "baseten/base-image:latest", info.Image)
	require.Equal(t, 4096, info.Memory)
	require.True(t, info.CreatedAt.Equal(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)), "CreatedAt %v", info.CreatedAt)
	require.Equal(t, "me", info.CreatedBy)
}

func TestSnapshotClient(t *testing.T) {
	t.Run("GetInfo", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("GET", "/v1/sandboxes/snapshots/snap-1", 200, snapshotRecord)
		info, err := snapshotClient(t, cp).GetInfo(t.Context(), SnapshotGetInfoOptions{ID: "snap-1"})
		require.NoError(t, err)
		require.Equal(t, "team_id=team-1", cp.lastRequest(t).query)
		requireSnapshotRecord(t, info)
	})

	t.Run("GetInfoRequiresID", func(t *testing.T) {
		cp := newControlPlane(t)
		_, err := snapshotClient(t, cp).GetInfo(t.Context(), SnapshotGetInfoOptions{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "ID is required")
		require.Len(t, cp.requests, 0)
	})

	t.Run("List", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("GET", "/v1/sandboxes/snapshots", 200,
			`{"items":[{"id":"a","name":"a","status":"READY"}],"pagination":{"has_more":true,"cursor":"c1"}}`)
		cp.respond("GET", "/v1/sandboxes/snapshots", 200,
			`{"items":[{"id":"b","name":"b","status":"PENDING","sandbox_deleted":true}],"pagination":{"has_more":false}}`)
		var ids []string
		var last *SnapshotInfo
		for info, err := range snapshotClient(t, cp).List(t.Context(), SnapshotListOptions{PageSize: 1}) {
			require.NoError(t, err)
			ids = append(ids, info.ID)
			last = info
		}
		require.Equal(t, "a,b", strings.Join(ids, ","))
		require.True(t, last.SandboxDeleted, "sandbox of b deleted")
		require.Equal(t, SnapshotStatusPending, last.Status)
		require.Len(t, cp.requests, 2)
		require.Equal(t, "limit=1&team_id=team-1", cp.requests[0].query)
		require.Equal(t, "cursor=c1&limit=1&team_id=team-1", cp.requests[1].query)
	})

	t.Run("Delete", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("DELETE", "/v1/sandboxes/snapshots/snap-1", 200, snapshotRecord)
		require.NoError(t, snapshotClient(t, cp).Delete(t.Context(), SnapshotDeleteOptions{ID: "snap-1"}))
		require.Equal(t, "DELETE", cp.lastRequest(t).method)
	})

	t.Run("DeleteNotFound", func(t *testing.T) {
		cp := newControlPlane(t)
		err := snapshotClient(t, cp).Delete(t.Context(), SnapshotDeleteOptions{ID: "missing"})
		apiErr := require.ErrorAs[*APIError](t, err)
		require.Equal(t, 404, apiErr.Status)
	})
}

func TestSandboxSnapshotCreate(t *testing.T) {
	t.Run("SendsName", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("POST", "/v1/sandboxes/instances/sb/snapshots", 201, snapshotRecord)
		info, err := sandboxSnapshots(t, cp).Create(t.Context(), SandboxSnapshotCreateOptions{Name: "before"})
		require.NoError(t, err)
		request := cp.lastRequest(t)
		require.Equal(t, "team_id=team-1", request.query)
		require.Equal(t, `{"name":"before"}`, request.body)
		requireSnapshotRecord(t, info)
	})

	t.Run("EmptyOptionsSendEmptyBody", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("POST", "/v1/sandboxes/instances/sb/snapshots", 201, snapshotRecord)
		_, err := sandboxSnapshots(t, cp).Create(t.Context(), SandboxSnapshotCreateOptions{})
		require.NoError(t, err)
		require.Equal(t, `{}`, cp.lastRequest(t).body)
	})

	t.Run("VolumeConflict", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("POST", "/v1/sandboxes/instances/sb/snapshots", 409, `{"code":"CONFLICT","message":"volume mounted"}`)
		_, err := sandboxSnapshots(t, cp).Create(t.Context(), SandboxSnapshotCreateOptions{})
		apiErr := require.ErrorAs[*APIError](t, err)
		require.Equal(t, 409, apiErr.Status)
	})
}

func TestSandboxSnapshotList(t *testing.T) {
	cp := newControlPlane(t)
	cp.respond("GET", "/v1/sandboxes/instances/sb/snapshots", 200, `{"items":[`+snapshotRecord+`],"pagination":{"has_more":false}}`)
	snapshots, err := sandboxSnapshots(t, cp).List(t.Context(), SandboxSnapshotListOptions{})
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	requireSnapshotRecord(t, &snapshots[0])
	require.Equal(t, "team_id=team-1", cp.lastRequest(t).query)
}

func TestSandboxSnapshotDelete(t *testing.T) {
	cp := newControlPlane(t)
	cp.respond("DELETE", "/v1/sandboxes/instances/sb/snapshots/before", 200, snapshotRecord)
	require.NoError(t, sandboxSnapshots(t, cp).Delete(t.Context(), SandboxSnapshotDeleteOptions{ID: "before"}))
	require.Equal(t, "DELETE", cp.lastRequest(t).method)
}

func TestSandboxSnapshotRestore(t *testing.T) {
	cp := newControlPlane(t)
	cp.respond("POST", "/v1/sandboxes/instances/sb/snapshots/before/restore", 202, snapshotRecord)
	result, err := sandboxSnapshots(t, cp).Restore(t.Context(), SandboxSnapshotRestoreOptions{ID: "before"})
	require.NoError(t, err)
	requireSnapshotRecord(t, result)
	require.Equal(t, "", cp.lastRequest(t).body)
}

func TestSandboxSnapshotsWithoutSandboxName(t *testing.T) {
	cp := newControlPlane(t)
	sb, err := cp.client(t, ClientOptions{}).SandboxFromURL(SandboxFromURLOptions{URL: "https://sb.example"})
	require.NoError(t, err)
	snapshots := sb.Snapshots()
	ctx := t.Context()
	errs := map[string]error{}
	_, errs["Create"] = snapshots.Create(ctx, SandboxSnapshotCreateOptions{})
	_, errs["List"] = snapshots.List(ctx, SandboxSnapshotListOptions{})
	errs["Delete"] = snapshots.Delete(ctx, SandboxSnapshotDeleteOptions{ID: "snap-1"})
	_, errs["Restore"] = snapshots.Restore(ctx, SandboxSnapshotRestoreOptions{ID: "snap-1"})
	require.Equal(t, 4, len(errs))
	for name, err := range errs {
		require.True(t, err != nil && strings.Contains(err.Error(), "snapshots need the sandbox's name"), "%s: got %v", name, err)
	}
	require.Len(t, cp.requests, 0)
}

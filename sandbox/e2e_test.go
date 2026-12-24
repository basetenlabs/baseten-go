package sandbox_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/basetenlabs/baseten-go/internal/require"
	"github.com/basetenlabs/baseten-go/sandbox"
)

var (
	e2eAPIKey = os.Getenv("BASETEN_E2E_TEST_API_KEY")
	e2eDomain = os.Getenv("BASETEN_E2E_TEST_DOMAIN")
	// Set to dump every request and response, for spotting server-side
	// anomalies. Credentials are masked.
	e2eDebug = os.Getenv("BASETEN_E2E_TEST_DEBUG") == "1"
)

// Allowed clock difference between this machine and the server when checking
// that a timestamp falls within the run.
const e2eClockSkew = time.Minute

// e2eRegion is where the suite creates every sandbox and volume.
// TODO: Temporary, while other regions' exec planes reject our tokens.
const e2eRegion = "us-was-1"

// e2eLabels are on every sandbox the suite creates.
var e2eLabels = map[string]string{"created_by": "e2e"}

// e2eSharedEnvs are the shared sandbox's env, by name.
var e2eSharedEnvs = map[string]sandbox.EnvValue{
	"E2E_PLAIN":  {Value: "plain-value", NonSecret: true},
	"E2E_SECRET": {Value: "secret-value"},
}

// The sandbox every e2e test shares, created on first use so runs without
// the e2e env never create one, and deleted by TestMain.
var shared struct {
	once    sync.Once
	started time.Time
	name    string
	info    *sandbox.Info
	err     error
}

// timeoutCleanupMargin is how long before go test's -timeout the resources in
// use are deleted. The timeout's panic ends the process without running any
// defer, t.Cleanup, or TestMain's code after m.Run, so nothing else would.
const timeoutCleanupMargin = 2 * time.Minute

// timeoutCleanups delete the resources in use if the run nears -timeout, by
// registration.
var timeoutCleanups struct {
	sync.Mutex
	next int
	fns  map[int]func(context.Context) error
	// Set once the cleanups have started, after which none can be added.
	stopping bool
}

func TestMain(m *testing.M) {
	// Parsed here rather than by m.Run, to read -timeout.
	flag.Parse()
	var watchdog *time.Timer
	timeout := flag.Lookup("test.timeout").Value.(flag.Getter).Get().(time.Duration)
	if timeout > timeoutCleanupMargin {
		watchdog = time.AfterFunc(timeout-timeoutCleanupMargin, runTimeoutCleanups)
	}
	code := m.Run()
	if shared.name != "" {
		if err := deleteSharedSandbox(); err != nil {
			log.Print(err)
			code = 1
		}
	}
	// Stopped only once the shared sandbox is deleted, so the watchdog still
	// covers a delete that hangs. If it already fired, its panic ends the run
	// once its cleanups finish.
	if watchdog != nil && !watchdog.Stop() {
		select {}
	}
	os.Exit(code)
}

func deleteSharedSandbox() error {
	if os.Getenv("BASETEN_E2E_TEST_KEEP_SANDBOX") != "" {
		log.Printf("BASETEN_E2E_TEST_KEEP_SANDBOX set; leaving sandbox %s in place", shared.name)
		return nil
	}
	client, err := sharedE2EClient()
	if err != nil {
		return err
	}
	deleted, err := client.Delete(context.Background(), sandbox.DeleteOptions{Name: shared.name})
	if isNotFound(err) && shared.err != nil {
		// A create that never got through leaves nothing to delete.
		return nil
	} else if err != nil {
		return fmt.Errorf("deleting sandbox %s: %w", shared.name, err)
	}
	if deleted.Name != shared.name || deleted.Status != sandbox.StatusDeleting {
		return fmt.Errorf("deleting sandbox %s returned %s as %s", shared.name, deleted.Name, deleted.Status)
	}
	return nil
}

// addTimeoutCleanup registers cleanup to run if the run nears -timeout,
// returning its key.
func addTimeoutCleanup(cleanup func(context.Context) error) int {
	timeoutCleanups.Lock()
	defer timeoutCleanups.Unlock()
	if timeoutCleanups.stopping {
		// Registration comes before creating, so parking here keeps the test
		// from creating anything the cleanups would miss. The watchdog's panic
		// ends it.
		timeoutCleanups.Unlock()
		select {}
	}
	if timeoutCleanups.fns == nil {
		timeoutCleanups.fns = map[int]func(context.Context) error{}
	}
	key := timeoutCleanups.next
	timeoutCleanups.next++
	timeoutCleanups.fns[key] = cleanup
	return key
}

// cleanupOnTimeout runs cleanup if the run nears -timeout while t is running.
func cleanupOnTimeout(t *testing.T, cleanup func(context.Context) error) {
	key := addTimeoutCleanup(cleanup)
	t.Cleanup(func() {
		timeoutCleanups.Lock()
		defer timeoutCleanups.Unlock()
		delete(timeoutCleanups.fns, key)
	})
}

// runTimeoutCleanups runs the registered cleanups, most recent first, so
// sandboxes go before the images and volumes they use. Then it ends the run as
// -timeout would, so no test goes on to create more.
func runTimeoutCleanups() {
	timeoutCleanups.Lock()
	timeoutCleanups.stopping = true
	var cleanups []func(context.Context) error
	for _, key := range slices.Backward(slices.Sorted(maps.Keys(timeoutCleanups.fns))) {
		cleanups = append(cleanups, timeoutCleanups.fns[key])
	}
	timeoutCleanups.Unlock()
	// All of them must finish before -timeout's own panic. Each gets an even
	// share of what is left, so one that stalls cannot take the others' time,
	// and what one leaves unused goes to the rest.
	deadline := time.Now().Add(timeoutCleanupMargin * 3 / 4)
	for i, cleanup := range cleanups {
		share := time.Until(deadline) / time.Duration(len(cleanups)-i)
		ctx, cancel := context.WithTimeout(context.Background(), share)
		if err := cleanup(ctx); err != nil {
			log.Printf("cleanup before -timeout failed: %v", err)
		}
		cancel()
	}
	debug.SetTraceback("all")
	panic(fmt.Sprintf("test run within %v of -timeout; deleted its resources first", timeoutCleanupMargin))
}

func skipOrFailE2E(t *testing.T) {
	t.Helper()
	if e2eAPIKey == "" {
		t.Skip("BASETEN_E2E_TEST_API_KEY not set")
	}
	if e2eDomain == "" {
		require.Fail(t, "BASETEN_E2E_TEST_API_KEY is set but BASETEN_E2E_TEST_DOMAIN is missing")
	}
}

// One client serves every e2e test, so a run mints one sandbox token instead of
// one per test, staying under the token endpoint's rate limit.
var sharedE2EClient = sync.OnceValues(func() (*sandbox.Client, error) {
	opts := sandbox.ClientOptions{APIKey: e2eAPIKey, BaseURL: "https://api." + e2eDomain}
	if e2eDebug {
		opts.HTTPClient = debugClient{}
	}
	return sandbox.NewClient(opts)
})

func e2eClient(t *testing.T) *sandbox.Client {
	t.Helper()
	skipOrFailE2E(t)
	client, err := sharedE2EClient()
	require.NoError(t, err)
	return client
}

// sharedSandbox returns the shared sandbox's name and record as of creation,
// creating it on first use.
func sharedSandbox(t *testing.T) (string, *sandbox.Info) {
	t.Helper()
	client := e2eClient(t)
	shared.once.Do(func() {
		shared.started = time.Now()
		// The name is known before creating, so even a partial create is
		// removed by TestMain, or before -timeout if the run nears it.
		shared.name = uniqueName()
		if os.Getenv("BASETEN_E2E_TEST_KEEP_SANDBOX") == "" {
			addTimeoutCleanup(func(ctx context.Context) error {
				if _, err := client.Delete(ctx, sandbox.DeleteOptions{Name: shared.name}); err != nil && !isNotFound(err) {
					return fmt.Errorf("deleting sandbox %s: %w", shared.name, err)
				}
				return nil
			})
		}
		_, shared.err = client.Create(context.Background(), sandbox.CreateOptions{
			Name:   shared.name,
			Region: e2eRegion,
			Labels: e2eLabels,
			// Left unset, E2E_DEFAULT keeps the server's default, which is
			// secret.
			Envs: mergeEnvs(e2eSharedEnvs, map[string]sandbox.EnvValue{"E2E_DEFAULT": {Value: "default-value"}}),
		})
		if shared.err == nil {
			shared.info, shared.err = waitDeployed(context.Background(), client, shared.name)
		}
	})
	if shared.err != nil {
		t.Fatalf("creating the shared sandbox failed: %v", shared.err)
	}
	return shared.name, shared.info
}

func sharedSandboxHandle(t *testing.T) *sandbox.Sandbox {
	t.Helper()
	name, _ := sharedSandbox(t)
	sb, err := e2eClient(t).Get(t.Context(), sandbox.GetOptions{Name: name})
	require.NoError(t, err)
	return sb
}

func mergeEnvs(maps ...map[string]sandbox.EnvValue) map[string]sandbox.EnvValue {
	merged := map[string]sandbox.EnvValue{}
	for _, m := range maps {
		for k, v := range m {
			merged[k] = v
		}
	}
	return merged
}

// uniqueName is a fresh name, so concurrent runs never clash.
func uniqueName() string {
	suffix := make([]byte, 4)
	rand.Read(suffix)
	return "go-e2e-" + hex.EncodeToString(suffix)
}

// waitDeployed polls until a sandbox is deployed, failing fast if it cannot
// be.
func waitDeployed(ctx context.Context, client *sandbox.Client, name string) (*sandbox.Info, error) {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		info, err := client.GetInfo(ctx, sandbox.GetInfoOptions{Name: name})
		if err != nil {
			return nil, err
		}
		switch {
		case info.Status == sandbox.StatusDeployed:
			return info, nil
		case info.Status != sandbox.StatusDeploying:
			return nil, fmt.Errorf("sandbox %s is %s, not deploying", name, info.Status)
		case time.Now().After(deadline):
			return nil, fmt.Errorf("sandbox %s is still deploying", name)
		}
		time.Sleep(time.Second)
	}
}

// requireWithinRun checks that a server timestamp falls between since and
// now, allowing for clock skew, which catches format and zone mistakes.
func requireWithinRun(t *testing.T, what string, since, ts time.Time) {
	t.Helper()
	if ts.Before(since.Add(-e2eClockSkew)) || ts.After(time.Now().Add(e2eClockSkew)) {
		t.Fatalf("%s %v is not between %v and now", what, ts, since)
	}
}

func TestE2EClient(t *testing.T) {
	client := e2eClient(t)
	sharedName, _ := sharedSandbox(t)

	t.Run("GetInfo", func(t *testing.T) {
		info, err := client.GetInfo(t.Context(), sandbox.GetInfoOptions{Name: sharedName})
		require.NoError(t, err)
		require.Equal(t, sharedName, info.Name)
		require.Equal(t, sandbox.StatusDeployed, info.Status)
		require.True(t, strings.HasPrefix(info.URL, "https://"), "url %q", info.URL)
		require.MapEqual(t, info.Labels, "created_by", "e2e")
		requireWithinRun(t, "created_at", shared.started, info.CreatedAt)
		// Only an env set as not secret comes back unmasked, and one left
		// unset is secret.
		require.Equal(t, sandbox.EnvValue{Value: "plain-value", NonSecret: true}, info.Envs["E2E_PLAIN"])
		require.Equal(t, sandbox.EnvValue{Value: "****"}, info.Envs["E2E_SECRET"])
		require.Equal(t, sandbox.EnvValue{Value: "****"}, info.Envs["E2E_DEFAULT"])
	})

	t.Run("GetByNameAndFromURL", func(t *testing.T) {
		info, err := client.GetInfo(t.Context(), sandbox.GetInfoOptions{Name: sharedName})
		require.NoError(t, err)
		byName, err := client.Get(t.Context(), sandbox.GetOptions{Name: sharedName})
		require.NoError(t, err)
		require.Equal(t, sharedName, byName.Name())
		require.Equal(t, strings.TrimRight(info.URL, "/"), byName.URL())
		fromURL, err := client.SandboxFromURL(sandbox.SandboxFromURLOptions{URL: info.URL})
		require.NoError(t, err)
		process, err := fromURL.Process().Exec(t.Context(), sandbox.ProcessExecOptions{Command: "true", WaitForCompletion: true})
		require.NoError(t, err)
		require.Equal(t, 0, process.ExitCode)
	})

	t.Run("List", func(t *testing.T) {
		var names []string
		for info, err := range client.List(t.Context(), sandbox.ListOptions{Query: sharedName}) {
			require.NoError(t, err)
			names = append(names, info.Name)
		}
		require.True(t, contains(names, sharedName), "%s not in %v", sharedName, names)
	})

	t.Run("CreateIfNotExists", func(t *testing.T) {
		before, err := client.GetInfo(t.Context(), sandbox.GetInfoOptions{Name: sharedName})
		require.NoError(t, err)
		created, err := client.Create(t.Context(), sandbox.CreateOptions{
			Name:              sharedName,
			CreateIfNotExists: true,
			Labels:            map[string]string{"other": "1"},
		})
		require.NoError(t, err)
		require.Equal(t, sharedName, created.Name())
		require.Equal(t, strings.TrimRight(before.URL, "/"), created.URL())
		require.True(t, before.CreatedAt.Equal(created.Info.CreatedAt), "created_at changed")
		// The existing configuration is kept, not replaced by the request's.
		require.Len(t, labelKeys(created.Info.Labels), len(before.Labels))
		require.MapEqual(t, created.Info.Labels, "created_by", "e2e")
	})

	// Changes only fields no other test on the shared sandbox depends on.
	t.Run("UpdateReplacesLabels", func(t *testing.T) {
		labels := map[string]string{"created_by": "e2e", "e2e_extra": "1"}
		updated, err := client.Update(t.Context(), sandbox.UpdateOptions{
			Name: sharedName,
			Lifecycle: &sandbox.Lifecycle{
				ExpirationPolicies:  []sandbox.ExpirationPolicy{{Type: sandbox.ExpirationPolicyTypeTTLIdle, After: time.Hour}},
				TerminatedRetention: 10 * time.Minute,
			},
			Labels: labels,
		})
		require.NoError(t, err)
		fetched, err := client.GetInfo(t.Context(), sandbox.GetInfoOptions{Name: sharedName})
		require.NoError(t, err)
		for _, info := range []*sandbox.Info{updated, fetched} {
			require.Len(t, info.Lifecycle.ExpirationPolicies, 1)
			require.Equal(t, sandbox.ExpirationPolicy{
				Type:   sandbox.ExpirationPolicyTypeTTLIdle,
				After:  time.Hour,
				Action: sandbox.ExpirationActionDelete,
			}, info.Lifecycle.ExpirationPolicies[0])
			require.Equal(t, 10*time.Minute, info.Lifecycle.TerminatedRetention)
			require.Len(t, labelKeys(info.Labels), 2)
			require.MapEqual(t, info.Labels, "e2e_extra", "1")
		}
		replaced, err := client.Update(t.Context(), sandbox.UpdateOptions{Name: sharedName, Labels: e2eLabels})
		require.NoError(t, err)
		require.Len(t, labelKeys(replaced.Labels), 1)
	})

	t.Run("UpdateWithNothingFails", func(t *testing.T) {
		_, err := client.Update(t.Context(), sandbox.UpdateOptions{Name: sharedName})
		apiErr := require.ErrorAs[*sandbox.APIError](t, err)
		require.Equal(t, http.StatusBadRequest, apiErr.Status)
	})

	t.Run("GetMissingFails", func(t *testing.T) {
		_, err := client.GetInfo(t.Context(), sandbox.GetInfoOptions{Name: sharedName + "-missing"})
		apiErr := require.ErrorAs[*sandbox.APIError](t, err)
		require.Equal(t, http.StatusNotFound, apiErr.Status)
		require.NotEqual(t, "", apiErr.Code)
	})

}

// Bounds on each volume state change TestE2EVolume waits for: deploying,
// resizing, detaching. Each has taken about 3s.
const (
	e2eVolumeWait = 30 * time.Second
	e2eVolumePoll = 200 * time.Millisecond
)

// TestE2EVolume walks one volume through its life: CRUD, then mounted in a
// sandbox and grown there. Each step depends on the previous one, so a failed step
// ends the test. Steps take ctx and register cleanups through the outer test,
// since a step's own context and cleanups end with the step.
func TestE2EVolume(t *testing.T) {
	client := e2eClient(t)
	volumes := client.Volumes()
	ctx := t.Context()
	started := time.Now()
	volumeName := uniqueName()
	t.Logf("volume %s", volumeName)
	step := func(name string, run func(t *testing.T)) {
		t.Helper()
		require.True(t, t.Run(name, run), "step %s failed", name)
	}

	// Cleanups run last-registered first, so sandboxes are deleted before the
	// volume, which cannot be deleted while mounted. Each timeout cleanup is
	// registered before its normal one, so it stays registered until the normal
	// one is done.
	cleanupOnTimeout(t, func(ctx context.Context) error {
		// Retries until the deleted sandboxes have let go of the volume.
		deadline := time.Now().Add(e2eVolumeWait)
		for {
			_, err := volumes.Delete(ctx, sandbox.VolumeDeleteOptions{Name: volumeName})
			if err == nil || isNotFound(err) {
				return nil
			} else if apiErrorStatus(err) != http.StatusConflict || time.Now().After(deadline) {
				return fmt.Errorf("deleting volume %s: %w", volumeName, err)
			}
			time.Sleep(e2eVolumePoll)
		}
	})
	t.Cleanup(func() {
		require.Eventually(t, e2eVolumeWait, e2eVolumePoll, func(attempt require.T) {
			_, err := volumes.Delete(context.Background(), sandbox.VolumeDeleteOptions{Name: volumeName})
			if err == nil || apiErrorStatus(err) == http.StatusNotFound {
				return
			}
			require.Equal(t, http.StatusConflict, apiErrorStatus(err))
			require.NoError(attempt, err)
		})
	})
	deleteSandboxOnCleanup := func(name string) {
		cleanupOnTimeout(t, func(ctx context.Context) error {
			if _, err := client.Delete(ctx, sandbox.DeleteOptions{Name: name}); err != nil && !isNotFound(err) {
				return fmt.Errorf("deleting sandbox %s: %w", name, err)
			}
			return nil
		})
		t.Cleanup(func() {
			_, err := client.Delete(context.Background(), sandbox.DeleteOptions{Name: name})
			if apiErrorStatus(err) != http.StatusNotFound {
				require.NoError(t, err)
			}
		})
	}
	var writerName string
	var writer *sandbox.Sandbox
	var initialMegabytes int

	step("CRUD", func(t *testing.T) {
		labels := maps.Clone(e2eLabels)
		labels["step"] = "create"
		created, err := volumes.Create(ctx, sandbox.VolumeCreateOptions{
			Name:          volumeName,
			SizeMegabytes: 512,
			Region:        e2eRegion,
			Labels:        labels,
		})
		require.NoError(t, err)
		require.Equal(t, volumeName, created.Name)
		// The server normalizes either input form to a size string.
		require.Equal(t, "512Mi", created.Size)
		require.Equal(t, e2eRegion, created.Region)
		require.Equal(t, "", created.AttachedTo)
		require.NotEqual(t, "", created.CreatedBy)
		requireWithinRun(t, "volume createdAt", started, created.CreatedAt)
		elapsed := require.Eventually(t, e2eVolumeWait, e2eVolumePoll, func(attempt require.T) {
			info, err := volumes.GetInfo(ctx, sandbox.VolumeGetInfoOptions{Name: volumeName})
			require.NoError(t, err)
			require.NotEqual(t, sandbox.VolumeStatusFailed, info.Status)
			require.Equal(attempt, sandbox.VolumeStatusDeployed, info.Status)
		})
		t.Logf("volume deployed %v after create returned", elapsed)

		info, err := volumes.GetInfo(ctx, sandbox.VolumeGetInfoOptions{Name: volumeName})
		require.NoError(t, err)
		require.MapEqual(t, info.Labels, "step", "create")

		found := false
		for listed, err := range volumes.List(ctx, sandbox.VolumeListOptions{Query: volumeName}) {
			require.NoError(t, err)
			if listed.Name == volumeName {
				found = true
				require.True(t, listed.Labels == nil, "list returned labels %v", listed.Labels)
			}
		}
		require.True(t, found, "volume %s not listed", volumeName)

		labels = maps.Clone(e2eLabels)
		labels["step"] = "update"
		updated, err := volumes.Update(ctx, sandbox.VolumeUpdateOptions{Name: volumeName, Labels: labels})
		require.NoError(t, err)
		require.Equal(t, "512Mi", updated.Size)
		require.MapEqual(t, updated.Labels, "step", "update")

		_, err = volumes.Update(ctx, sandbox.VolumeUpdateOptions{Name: volumeName, SizeMegabytes: 256})
		apiErr := require.ErrorAs[*sandbox.APIError](t, err)
		require.Equal(t, http.StatusBadRequest, apiErr.Status)
	})

	step("Mount", func(t *testing.T) {
		writerName = uniqueName()
		t.Logf("writer sandbox %s", writerName)
		deleteSandboxOnCleanup(writerName)
		writerCreated, err := client.Create(ctx, sandbox.CreateOptions{
			Name:    writerName,
			Region:  e2eRegion,
			Labels:  e2eLabels,
			Volumes: []sandbox.VolumeMount{{Name: volumeName, MountPath: "/data"}},
		})
		require.NoError(t, err)
		require.Len(t, writerCreated.Info.Volumes, 1)
		require.Equal(t, sandbox.VolumeMount{Name: volumeName, MountPath: "/data"}, writerCreated.Info.Volumes[0])
		deployStarted := time.Now()
		_, err = waitDeployed(ctx, client, writerName)
		require.NoError(t, err)
		t.Logf("sandbox with volume deployed in %v", time.Since(deployStarted))

		info, err := volumes.GetInfo(ctx, sandbox.VolumeGetInfoOptions{Name: volumeName})
		require.NoError(t, err)
		require.Equal(t, writerName, info.AttachedTo)

		writer = writerCreated.Sandbox
		require.NoError(t, writer.FS().Write(ctx, sandbox.FileSystemWriteOptions{Path: "/data/persisted.txt", Content: "persisted"}))
		initialMegabytes = volumeDiskMegabytes(t, writer)
		t.Logf("df reports %d MB for a 512 MB volume", initialMegabytes)

		_, err = volumes.Delete(ctx, sandbox.VolumeDeleteOptions{Name: volumeName})
		require.Equal(t, http.StatusConflict, apiErrorStatus(err))

		grown, err := volumes.Update(ctx, sandbox.VolumeUpdateOptions{Name: volumeName, Size: "1Gi"})
		require.NoError(t, err)
		require.Equal(t, "1Gi", grown.Size)
		elapsed := require.Eventually(t, e2eVolumeWait, e2eVolumePoll, func(attempt require.T) {
			megabytes := volumeDiskMegabytes(t, writer)
			require.True(attempt, megabytes > initialMegabytes, "df still reports %d MB", megabytes)
		})
		t.Logf("sandbox saw the grown volume %v after update returned", elapsed)
	})

	step("Delete", func(t *testing.T) {
		_, err := client.Delete(ctx, sandbox.DeleteOptions{Name: writerName})
		require.NoError(t, err)
		var deleted *sandbox.VolumeInfo
		elapsed := require.Eventually(t, e2eVolumeWait, e2eVolumePoll, func(attempt require.T) {
			deleted, err = volumes.Delete(ctx, sandbox.VolumeDeleteOptions{Name: volumeName})
			if err != nil {
				require.Equal(t, http.StatusConflict, apiErrorStatus(err))
			}
			require.NoError(attempt, err)
		})
		t.Logf("volume deletable %v after sandbox delete returned", elapsed)
		require.Equal(t, sandbox.VolumeStatusDeleting, deleted.Status)
	})
}

func TestE2EDrive(t *testing.T) {
	skipOrFailE2E(t)
	managementOpts := client.ManagementClientOptions{APIKey: e2eAPIKey, BaseURL: "https://api." + e2eDomain}
	if e2eDebug {
		managementOpts.HTTPClient = debugClient{}
	}
	management, err := client.NewManagementClient(managementOpts)
	require.NoError(t, err)
	drives := management.Drives()
	ctx := t.Context()
	started := time.Now()
	driveName := uniqueName()
	t.Logf("drive %s", driveName)
	step := func(name string, run func(t *testing.T)) {
		t.Helper()
		require.True(t, t.Run(name, run), "step %s failed", name)
	}

	// Registered before the normal cleanup, so it stays registered until that
	// is done.
	cleanupOnTimeout(t, func(ctx context.Context) error {
		_, err := drives.Delete(ctx, client.DriveDeleteOptions{Name: driveName})
		var responseErr *managementapi.ResponseError
		if err != nil && (!errors.As(err, &responseErr) || responseErr.StatusCode != http.StatusNotFound) {
			return fmt.Errorf("deleting drive %s: %w", driveName, err)
		}
		return nil
	})
	t.Cleanup(func() {
		_, err := drives.Delete(context.Background(), client.DriveDeleteOptions{Name: driveName})
		var responseErr *managementapi.ResponseError
		if !errors.As(err, &responseErr) || responseErr.StatusCode != http.StatusNotFound {
			require.NoError(t, err)
		}
	})

	step("CRUD", func(t *testing.T) {
		labels := maps.Clone(e2eLabels)
		labels["step"] = "create"
		created, err := drives.Create(ctx, client.DriveCreateOptions{Name: driveName, Region: e2eRegion, Labels: labels})
		require.NoError(t, err)
		require.Equal(t, driveName, created.Name)
		require.Equal(t, e2eRegion, created.Region)
		require.NotEqual(t, "", created.CreatedBy)
		requireWithinRun(t, "drive createdAt", started, created.CreatedAt)

		info, err := drives.GetInfo(ctx, client.DriveGetInfoOptions{Name: driveName})
		require.NoError(t, err)
		require.MapEqual(t, info.Labels, "step", "create")

		found := false
		for listed, err := range drives.List(ctx, client.DriveListOptions{Query: driveName}) {
			require.NoError(t, err)
			found = found || listed.Name == driveName
		}
		require.True(t, found, "drive %s not listed", driveName)

		labels = maps.Clone(e2eLabels)
		labels["step"] = "update"
		updated, err := drives.Update(ctx, client.DriveUpdateOptions{Name: driveName, Labels: labels})
		require.NoError(t, err)
		require.MapEqual(t, updated.Labels, "step", "update")
	})

	step("Mount", func(t *testing.T) {
		sb := sharedSandboxHandle(t)
		firstPath, secondPath := "/mnt/"+driveName+"-a", "/mnt/"+driveName+"-b"
		t.Cleanup(func() {
			for _, mountPath := range []string{firstPath, secondPath} {
				sb.Drives().Unmount(context.Background(), sandbox.DriveUnmountOptions{MountPath: mountPath})
			}
		})

		mounted, err := sb.Drives().Mount(ctx, sandbox.DriveMountOptions{Name: driveName, MountPath: firstPath})
		require.NoError(t, err)
		require.Equal(t, driveName, mounted.DriveName)
		require.Equal(t, firstPath, mounted.MountPath)
		mounts, err := sb.Drives().ListMounts(ctx)
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(mounts, func(m sandbox.DriveMount) bool {
			return m.DriveName == driveName && m.MountPath == firstPath
		}), "mount not listed in %v", mounts)
		require.NoError(t, sb.FS().Write(ctx, sandbox.FileSystemWriteOptions{Path: firstPath + "/persisted.txt", Content: "persisted"}))
		require.NoError(t, sb.Drives().Unmount(ctx, sandbox.DriveUnmountOptions{MountPath: firstPath}))

		_, err = sb.Drives().Mount(ctx, sandbox.DriveMountOptions{Name: driveName, MountPath: secondPath})
		require.NoError(t, err)
		content, err := sb.FS().ReadBytes(ctx, sandbox.FileSystemReadBytesOptions{Path: secondPath + "/persisted.txt"})
		require.NoError(t, err)
		require.Equal(t, "persisted", string(content))
		require.NoError(t, sb.Drives().Unmount(ctx, sandbox.DriveUnmountOptions{MountPath: secondPath}))
	})

	step("Delete", func(t *testing.T) {
		deleted, err := drives.Delete(ctx, client.DriveDeleteOptions{Name: driveName})
		require.NoError(t, err)
		require.Equal(t, client.DriveStatusDeleting, deleted.Status)
	})
}

// apiErrorStatus is err's HTTP status, or 0 when it is not an API error.
func apiErrorStatus(err error) int {
	var apiErr *sandbox.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return 0
}

// volumeDiskMegabytes is the size df reports for the volume mounted at /data.
func volumeDiskMegabytes(t *testing.T, sb *sandbox.Sandbox) int {
	t.Helper()
	process, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{
		Command:           "sh -c 'df -m /data | tail -n 1'",
		WaitForCompletion: true,
	})
	require.NoError(t, err)
	require.Equal(t, 0, process.ExitCode)
	fields := strings.Fields(process.Stdout)
	require.True(t, len(fields) >= 2, "unexpected df output %q", process.Stdout)
	megabytes, err := strconv.Atoi(fields[1])
	require.NoError(t, err)
	return megabytes
}

func TestE2EImageListLibrary(t *testing.T) {
	client := e2eClient(t)
	images, err := client.Images().ListLibrary(t.Context(), sandbox.ImageListLibraryOptions{})
	require.NoError(t, err)
	var base *sandbox.ImageLibraryInfo
	for i, image := range images {
		require.NotEqual(t, "", image.Image)
		if image.Name == "base-image" {
			base = &images[i]
		}
	}
	require.True(t, base != nil, "no base-image in the library")
	require.Equal(t, "baseten/base-image:latest", base.Image)
}

func TestE2EProcess(t *testing.T) {
	sb := sharedSandboxHandle(t)

	t.Run("RunsToCompletion", func(t *testing.T) {
		started := time.Now()
		process, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{
			Command:           "sh -c 'echo out; echo err >&2; exit 3'",
			WaitForCompletion: true,
		})
		require.NoError(t, err)
		require.Equal(t, 3, process.ExitCode)
		require.Equal(t, "out", strings.TrimSpace(process.Stdout))
		require.Equal(t, "err", strings.TrimSpace(process.Stderr))
		requireWithinRun(t, "startedAt", started, process.StartedAt)
		requireWithinRun(t, "completedAt", started, process.CompletedAt)
	})

	t.Run("WorkingDir", func(t *testing.T) {
		process, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{
			Command:           "pwd",
			WorkingDir:        "/tmp",
			WaitForCompletion: true,
		})
		require.NoError(t, err)
		require.Equal(t, "/tmp", strings.TrimSpace(process.Stdout))
	})

	t.Run("SandboxEnv", func(t *testing.T) {
		process, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{
			Command:           "sh -c 'echo $E2E_PLAIN; echo $E2E_SECRET'",
			WaitForCompletion: true,
		})
		require.NoError(t, err)
		require.Equal(t, "plain-value\nsecret-value", strings.TrimSpace(process.Stdout))
	})

	t.Run("CommandEnv", func(t *testing.T) {
		process, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{
			Command:           "sh -c 'echo $E2E_EXEC'",
			Env:               map[string]string{"E2E_EXEC": "exec-value"},
			WaitForCompletion: true,
		})
		require.NoError(t, err)
		require.Equal(t, "exec-value", strings.TrimSpace(process.Stdout))
	})

	t.Run("GetsListsAndWaitsForBackgroundProcess", func(t *testing.T) {
		name := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "sh -c 'sleep 1; echo done'"})
		got, err := sb.Process().Get(t.Context(), sandbox.ProcessGetOptions{Identifier: name})
		require.NoError(t, err)
		require.Equal(t, name, got.Name)
		require.Equal(t, sandbox.ProcessStatusRunning, got.Status)
		require.True(t, got.CompletedAt.IsZero(), "completedAt %v while running", got.CompletedAt)
		processes, err := sb.Process().List(t.Context(), sandbox.ProcessListOptions{})
		require.NoError(t, err)
		var names []string
		for _, process := range processes {
			names = append(names, process.Name)
		}
		require.True(t, contains(names, name), "%s not in %v", name, names)

		finished, err := sb.Process().Wait(t.Context(), sandbox.ProcessWaitOptions{Identifier: name})
		require.NoError(t, err)
		require.Equal(t, sandbox.ProcessStatusCompleted, finished.Status)
		require.Equal(t, 0, finished.ExitCode)
		logs, err := sb.Process().Logs(t.Context(), sandbox.ProcessLogsOptions{Identifier: got.PID})
		require.NoError(t, err)
		require.Equal(t, "done", strings.TrimSpace(logs.Stdout))
	})

	t.Run("StopsAndKills", func(t *testing.T) {
		stopped := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "sleep 300"})
		killed := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "sleep 300"})
		require.NoError(t, sb.Process().Stop(t.Context(), sandbox.ProcessStopOptions{Identifier: stopped}))
		require.NoError(t, sb.Process().Kill(t.Context(), sandbox.ProcessKillOptions{Identifier: killed}))
		for identifier, status := range map[string]sandbox.ProcessStatus{
			stopped: sandbox.ProcessStatusStopped,
			killed:  sandbox.ProcessStatusKilled,
		} {
			process, err := sb.Process().Wait(t.Context(), sandbox.ProcessWaitOptions{Identifier: identifier})
			require.NoError(t, err)
			require.Equal(t, status, process.Status)
		}
	})

	t.Run("WritesAndClosesStdin", func(t *testing.T) {
		name := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "cat", Stdin: true})
		require.NoError(t, sb.Process().WriteStdin(t.Context(), sandbox.ProcessWriteStdinOptions{Identifier: name, Data: []byte("hello\n")}))
		require.NoError(t, sb.Process().WriteStdin(t.Context(), sandbox.ProcessWriteStdinOptions{Identifier: name, Data: []byte("more\n")}))
		require.NoError(t, sb.Process().CloseStdin(t.Context(), sandbox.ProcessCloseStdinOptions{Identifier: name}))
		finished, err := sb.Process().Wait(t.Context(), sandbox.ProcessWaitOptions{Identifier: name})
		require.NoError(t, err)
		require.True(t, finished.Stdin, "stdin not recorded")
		require.Equal(t, sandbox.ProcessStatusCompleted, finished.Status)
		require.Equal(t, "hello\nmore\n", finished.Stdout)
	})

	t.Run("WriteStdinWithoutStdinFails", func(t *testing.T) {
		name := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "sleep 300"})
		err := sb.Process().WriteStdin(t.Context(), sandbox.ProcessWriteStdinOptions{Identifier: name, Data: []byte("hello\n")})
		apiErr := require.ErrorAs[*sandbox.APIError](t, err)
		require.Equal(t, http.StatusConflict, apiErr.Status)
	})

	t.Run("StreamLogsOfRunningProcess", func(t *testing.T) {
		name := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "sh -c 'sleep 1; echo a; echo b >&2; echo c'"})
		lines := streamLogLines(t, sb, name)
		// Order holds within each stream, not between them.
		require.Equal(t, "stdout:a,stdout:c", filterLogLines(lines, sandbox.ProcessStreamStdout))
		require.Equal(t, "stderr:b", filterLogLines(lines, sandbox.ProcessStreamStderr))
		require.Len(t, lines, 3)
	})

	t.Run("StreamLogsOfFinishedProcessFromStart", func(t *testing.T) {
		name := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "sh -c 'echo a; echo b'"})
		_, err := sb.Process().Wait(t.Context(), sandbox.ProcessWaitOptions{Identifier: name})
		require.NoError(t, err)
		require.Equal(t, "stdout:a,stdout:b", filterLogLines(streamLogLines(t, sb, name), ""))
	})

	t.Run("WaitTimeoutLeavesProcessRunning", func(t *testing.T) {
		name := startProcess(t, sb, sandbox.ProcessExecOptions{Command: "sleep 300"})
		_, err := sb.Process().Wait(t.Context(), sandbox.ProcessWaitOptions{Identifier: name, Timeout: time.Second})
		timeoutErr := require.ErrorAs[*sandbox.ProcessWaitTimeoutError](t, err)
		require.Equal(t, name, timeoutErr.Identifier)
		process, err := sb.Process().Get(t.Context(), sandbox.ProcessGetOptions{Identifier: name})
		require.NoError(t, err)
		require.Equal(t, sandbox.ProcessStatusRunning, process.Status)
	})

	t.Run("ExecStreamOutputThenExit", func(t *testing.T) {
		var stdout, stderr strings.Builder
		var exit *sandbox.ProcessInfo
		for event, err := range sb.Process().ExecStream(t.Context(), sandbox.ProcessExecStreamOptions{
			Command: `sh -c 'printf "a\n\nb\n"; echo e >&2; exit 2'`,
		}) {
			require.NoError(t, err)
			require.True(t, exit == nil, "event after exit")
			switch event.TextStream {
			case sandbox.ProcessStreamStdout:
				stdout.WriteString(event.Text)
			case sandbox.ProcessStreamStderr:
				stderr.WriteString(event.Text)
			}
			exit = event.Exit
		}
		require.True(t, exit != nil, "no exit event")
		require.Equal(t, 2, exit.ExitCode)
		// Chunks follow the process's writes, so only what they join to is
		// fixed.
		require.Equal(t, "a\n\nb\n", stdout.String())
		require.Equal(t, "e\n", stderr.String())
	})

	t.Run("ExecStreamPromptBeforeNewline", func(t *testing.T) {
		name := uniqueName()
		t.Cleanup(func() { killQuietly(sb, name) })
		var stdout string
		for event, err := range sb.Process().ExecStream(t.Context(), sandbox.ProcessExecStreamOptions{
			Command: `sh -c 'printf "Continue? "; read answer; echo "got $answer"'`,
			Name:    name,
			Stdin:   true,
		}) {
			require.NoError(t, err)
			if event.Exit != nil {
				require.Equal(t, 0, event.Exit.ExitCode)
				break
			}
			if event.TextStream != sandbox.ProcessStreamStdout {
				continue
			}
			stdout += event.Text
			// The process blocks on the read, so this only happens if the
			// prompt arrived without its line being finished.
			if stdout == "Continue? " {
				require.NoError(t, sb.Process().WriteStdin(t.Context(), sandbox.ProcessWriteStdinOptions{Identifier: name, Data: []byte("yes\n")}))
			}
		}
		require.Equal(t, "Continue? got yes\n", stdout)
	})

	// The sandbox sends output as JSON strings, replacing invalid UTF-8 with
	// U+FFFD before it reaches the SDK.
	t.Run("NonUTF8OutputReplaced", func(t *testing.T) {
		process, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{
			Command:           `printf 'a\377b'`,
			WaitForCompletion: true,
		})
		require.NoError(t, err)
		require.Equal(t, "a�b", process.Stdout)
		logs, err := sb.Process().Logs(t.Context(), sandbox.ProcessLogsOptions{Identifier: process.PID})
		require.NoError(t, err)
		require.Equal(t, "a�b", logs.Stdout)
		var streamed strings.Builder
		for event, err := range sb.Process().ExecStream(t.Context(), sandbox.ProcessExecStreamOptions{Command: `printf 'a\377b'`}) {
			require.NoError(t, err)
			streamed.WriteString(event.Text)
		}
		require.Equal(t, "a�b", streamed.String())
	})

	t.Run("UnknownProcessFails", func(t *testing.T) {
		_, err := sb.Process().Logs(t.Context(), sandbox.ProcessLogsOptions{Identifier: uniqueName()})
		apiErr := require.ErrorAs[*sandbox.APIError](t, err)
		require.Equal(t, http.StatusNotFound, apiErr.Status)
		_, err = sb.Process().Get(t.Context(), sandbox.ProcessGetOptions{Identifier: uniqueName()})
		apiErr = require.ErrorAs[*sandbox.APIError](t, err)
		require.Equal(t, http.StatusNotFound, apiErr.Status)
	})
}

// startProcess starts a background process under a fresh name, killed when the
// test ends, and returns the name.
func startProcess(t *testing.T, sb *sandbox.Sandbox, opts sandbox.ProcessExecOptions) string {
	t.Helper()
	opts.Name = uniqueName()
	t.Cleanup(func() { killQuietly(sb, opts.Name) })
	started, err := sb.Process().Exec(t.Context(), opts)
	require.NoError(t, err)
	require.Equal(t, opts.Name, started.Name)
	return opts.Name
}

// killQuietly kills a process the test may already have ended, so cleanup
// never masks the test's own failure.
func killQuietly(sb *sandbox.Sandbox, identifier string) {
	_ = sb.Process().Kill(context.Background(), sandbox.ProcessKillOptions{Identifier: identifier})
}

func streamLogLines(t *testing.T, sb *sandbox.Sandbox, identifier string) []sandbox.ProcessLogLine {
	t.Helper()
	var lines []sandbox.ProcessLogLine
	for line, err := range sb.Process().StreamLogs(t.Context(), sandbox.ProcessStreamLogsOptions{Identifier: identifier}) {
		require.NoError(t, err)
		lines = append(lines, line)
	}
	return lines
}

// filterLogLines joins the lines from one stream, or all when stream is empty,
// as "stream:text".
func filterLogLines(lines []sandbox.ProcessLogLine, stream sandbox.ProcessStream) string {
	var parts []string
	for _, line := range lines {
		if stream == "" || line.TextStream == stream {
			parts = append(parts, string(line.TextStream)+":"+line.Text)
		}
	}
	return strings.Join(parts, ",")
}

func TestE2EFileSystem(t *testing.T) {
	sb := sharedSandboxHandle(t)
	fs := sb.FS()

	// A directory of the test's own, so tests on the shared sandbox never see
	// each other's files.
	testDir := func(t *testing.T) string {
		t.Helper()
		dir := "/tmp/e2e-fs/" + uniqueName()
		require.NoError(t, fs.Mkdir(t.Context(), sandbox.FileSystemMkdirOptions{Path: dir}))
		return dir
	}
	read := func(t *testing.T, path string) string {
		t.Helper()
		content, err := fs.Read(t.Context(), sandbox.FileSystemReadOptions{Path: path})
		require.NoError(t, err)
		return content
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		require.NoError(t, fs.Write(t.Context(), sandbox.FileSystemWriteOptions{Path: path, Content: content}))
	}
	mode := func(t *testing.T, path string) string {
		t.Helper()
		process, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{
			Command:           "stat -c %a '" + path + "'",
			WaitForCompletion: true,
		})
		require.NoError(t, err)
		return strings.TrimSpace(process.Stdout)
	}

	t.Run("WritesAndReads", func(t *testing.T) {
		dir := testDir(t)
		write(t, dir+"/hello.txt", "hello")
		require.Equal(t, "hello", read(t, dir+"/hello.txt"))
	})

	t.Run("WritesIntoMissingDirectories", func(t *testing.T) {
		dir := testDir(t)
		write(t, dir+"/a/b/c.txt", "nested")
		require.Equal(t, "nested", read(t, dir+"/a/b/c.txt"))
	})

	t.Run("WritesAndReadsRelativePath", func(t *testing.T) {
		path := uniqueName() + ".txt"
		write(t, path, "relative")
		t.Cleanup(func() {
			require.NoError(t, fs.Remove(context.Background(), sandbox.FileSystemRemoveOptions{Path: path}))
		})
		require.Equal(t, "relative", read(t, path))
	})

	t.Run("ReadMissingFails", func(t *testing.T) {
		dir := testDir(t)
		_, err := fs.Read(t.Context(), sandbox.FileSystemReadOptions{Path: dir + "/missing.txt"})
		apiErr := require.ErrorAs[*sandbox.APIError](t, err)
		require.Equal(t, http.StatusNotFound, apiErr.Status)
	})

	t.Run("NamesNeedingEscaping", func(t *testing.T) {
		dir := testDir(t)
		path := dir + "/a b%#?.txt"
		write(t, path, "escaped")
		require.Equal(t, "escaped", read(t, path))
		require.NoError(t, fs.WriteBytes(t.Context(), sandbox.FileSystemWriteBytesOptions{Path: path, Content: []byte{1, 2, 3}}))
		content, err := fs.ReadBytes(t.Context(), sandbox.FileSystemReadBytesOptions{Path: path})
		require.NoError(t, err)
		require.True(t, bytes.Equal([]byte{1, 2, 3}, content), "content %v", content)
		listing, err := fs.List(t.Context(), sandbox.FileSystemListOptions{Path: dir})
		require.NoError(t, err)
		require.Len(t, listing.Files, 1)
		require.Equal(t, "a b%#?.txt", listing.Files[0].Name)
	})

	t.Run("RoundTripsEveryByteValue", func(t *testing.T) {
		dir := testDir(t)
		all := make([]byte, 256)
		for i := range all {
			all[i] = byte(i)
		}
		require.NoError(t, fs.WriteBytes(t.Context(), sandbox.FileSystemWriteBytesOptions{Path: dir + "/all.bin", Content: all}))
		content, err := fs.ReadBytes(t.Context(), sandbox.FileSystemReadBytesOptions{Path: dir + "/all.bin"})
		require.NoError(t, err)
		require.True(t, bytes.Equal(all, content), "content differs")
	})

	t.Run("WriteBytesWithPermissions", func(t *testing.T) {
		dir := testDir(t)
		require.NoError(t, fs.WriteBytes(t.Context(), sandbox.FileSystemWriteBytesOptions{
			Path:        dir + "/run.sh",
			Content:     []byte("#!/bin/sh\necho ran\n"),
			Permissions: "0755",
		}))
		require.Equal(t, "755", mode(t, dir+"/run.sh"))
		ran, err := sb.Process().Exec(t.Context(), sandbox.ProcessExecOptions{Command: dir + "/run.sh", WaitForCompletion: true})
		require.NoError(t, err)
		require.Equal(t, "ran", strings.TrimSpace(ran.Stdout))
		// An existing file keeps its mode.
		require.NoError(t, fs.WriteBytes(t.Context(), sandbox.FileSystemWriteBytesOptions{
			Path:        dir + "/run.sh",
			Content:     []byte("#!/bin/sh\necho again\n"),
			Permissions: "0700",
		}))
		require.Equal(t, "755", mode(t, dir+"/run.sh"))
	})

	t.Run("WriteBytesOverThresholdInParts", func(t *testing.T) {
		dir := testDir(t)
		// Three parts, the last one partial, in a pattern that does not line
		// up with the part size, so a part off by any number of bytes shows.
		content := make([]byte, 12<<20+17)
		for i := range content {
			content[i] = byte(i % 251)
		}
		require.NoError(t, fs.WriteBytes(t.Context(), sandbox.FileSystemWriteBytesOptions{
			Path:        dir + "/big.bin",
			Content:     content,
			Permissions: "0755",
		}))
		got, err := fs.ReadBytes(t.Context(), sandbox.FileSystemReadBytesOptions{Path: dir + "/big.bin"})
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, got), "read %d bytes, want %d exactly as written", len(got), len(content))
		require.Equal(t, "755", mode(t, dir+"/big.bin"))
	})

	t.Run("WriteOverThresholdInParts", func(t *testing.T) {
		dir := testDir(t)
		// Two bytes each in UTF-8, with a line number so parts out of order
		// show.
		var content strings.Builder
		for i := range 1_000_000 {
			fmt.Fprintf(&content, "%d é\n", i)
		}
		write(t, dir+"/big.txt", content.String())
		require.True(t, read(t, dir+"/big.txt") == content.String(), "content differs")
	})

	t.Run("MkdirWithPermissions", func(t *testing.T) {
		dir := testDir(t)
		require.NoError(t, fs.Mkdir(t.Context(), sandbox.FileSystemMkdirOptions{Path: dir + "/private", Permissions: "0700"}))
		require.Equal(t, "700", mode(t, dir+"/private"))
	})

	t.Run("ReadDirectoryAndListFileFail", func(t *testing.T) {
		dir := testDir(t)
		write(t, dir+"/f.txt", "f")
		_, err := fs.Read(t.Context(), sandbox.FileSystemReadOptions{Path: dir})
		require.Error(t, err)
		require.Contains(t, err.Error(), "is a directory")
		_, err = fs.ReadBytes(t.Context(), sandbox.FileSystemReadBytesOptions{Path: dir})
		require.Error(t, err)
		require.Contains(t, err.Error(), "is a directory")
		_, err = fs.List(t.Context(), sandbox.FileSystemListOptions{Path: dir + "/f.txt"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "is a file")
	})

	t.Run("MkdirMakesParentsAndRepeats", func(t *testing.T) {
		dir := testDir(t)
		require.NoError(t, fs.Mkdir(t.Context(), sandbox.FileSystemMkdirOptions{Path: dir + "/x/y/z"}))
		require.NoError(t, fs.Mkdir(t.Context(), sandbox.FileSystemMkdirOptions{Path: dir + "/x/y/z"}))
		listing, err := fs.List(t.Context(), sandbox.FileSystemListOptions{Path: dir + "/x/y"})
		require.NoError(t, err)
		require.Len(t, listing.Subdirectories, 1)
		require.Equal(t, "z", listing.Subdirectories[0].Name)
	})

	t.Run("Lists", func(t *testing.T) {
		dir := testDir(t)
		before := time.Now()
		write(t, dir+"/a.txt", "12345")
		require.NoError(t, fs.Mkdir(t.Context(), sandbox.FileSystemMkdirOptions{Path: dir + "/sub"}))
		listing, err := fs.List(t.Context(), sandbox.FileSystemListOptions{Path: dir})
		require.NoError(t, err)
		require.Equal(t, dir, listing.Path)
		require.Len(t, listing.Subdirectories, 1)
		require.Equal(t, "sub", listing.Subdirectories[0].Name)
		require.Len(t, listing.Files, 1)
		file := listing.Files[0]
		require.Equal(t, "a.txt", file.Name)
		require.Equal(t, dir+"/a.txt", file.Path)
		require.Equal(t, int64(5), file.Size)
		requireWithinRun(t, "lastModified", before, file.LastModified)
	})

	t.Run("RemovesNonEmptyDirectoryOnlyRecursively", func(t *testing.T) {
		dir := testDir(t)
		write(t, dir+"/f.txt", "f")
		require.NoError(t, fs.Remove(t.Context(), sandbox.FileSystemRemoveOptions{Path: dir + "/f.txt"}))
		_, err := fs.Read(t.Context(), sandbox.FileSystemReadOptions{Path: dir + "/f.txt"})
		require.True(t, isNotFound(err), "read after remove: %v", err)

		write(t, dir+"/d/g.txt", "g")
		err = fs.Remove(t.Context(), sandbox.FileSystemRemoveOptions{Path: dir + "/d"})
		require.ErrorAs[*sandbox.APIError](t, err)
		require.NoError(t, fs.Remove(t.Context(), sandbox.FileSystemRemoveOptions{Path: dir + "/d", Recursive: true}))
		_, err = fs.List(t.Context(), sandbox.FileSystemListOptions{Path: dir + "/d"})
		require.True(t, isNotFound(err), "list after remove: %v", err)
	})

	t.Run("FindsByPatternAndType", func(t *testing.T) {
		dir := testDir(t)
		require.NoError(t, fs.WriteTree(t.Context(), sandbox.FileSystemWriteTreeOptions{
			Path:  dir,
			Files: map[string]string{"a.ts": "a", "b.js": "b", "sub/c.ts": "c"},
		}))
		ts, err := fs.Find(t.Context(), sandbox.FileSystemFindOptions{Path: dir, Patterns: []string{"*.ts"}})
		require.NoError(t, err)
		var paths []string
		for _, match := range ts.Matches {
			paths = append(paths, match.Path)
		}
		slices.Sort(paths)
		// Relative to the searched path, as observed from the server.
		require.Equal(t, "a.ts,sub/c.ts", strings.Join(paths, ","))
		require.Equal(t, 2, ts.Total)
		dirs, err := fs.Find(t.Context(), sandbox.FileSystemFindOptions{Path: dir, Type: sandbox.FileSystemEntryTypeDirectory})
		require.NoError(t, err)
		paths = nil
		for _, match := range dirs.Matches {
			require.Equal(t, sandbox.FileSystemEntryTypeDirectory, match.Type)
			paths = append(paths, match.Path)
		}
		require.True(t, contains(paths, "sub"), "sub not in %v", paths)
	})

	t.Run("Greps", func(t *testing.T) {
		dir := testDir(t)
		require.NoError(t, fs.WriteTree(t.Context(), sandbox.FileSystemWriteTreeOptions{
			Path:  dir,
			Files: map[string]string{"a.txt": "one\nfind Needle here\nthree\n", "b.txt": "nothing\n"},
		}))
		found, err := fs.Grep(t.Context(), sandbox.FileSystemGrepOptions{Path: dir, Query: "needle"})
		require.NoError(t, err)
		require.Equal(t, 1, found.Total)
		require.Len(t, found.Matches, 1)
		// Relative to the searched path, as observed from the server.
		require.Equal(t, "a.txt", found.Matches[0].Path)
		require.Equal(t, 2, found.Matches[0].Line)
		require.Equal(t, "find Needle here", found.Matches[0].Text)
		require.Equal(t, "", found.Matches[0].Context)
		withContext, err := fs.Grep(t.Context(), sandbox.FileSystemGrepOptions{Path: dir, Query: "needle", ContextLines: 1})
		require.NoError(t, err)
		require.Len(t, withContext.Matches, 1)
		require.Equal(t, "one\nfind Needle here\nthree", withContext.Matches[0].Context)
		exact, err := fs.Grep(t.Context(), sandbox.FileSystemGrepOptions{Path: dir, Query: "needle", CaseSensitive: true})
		require.NoError(t, err)
		require.Equal(t, 0, exact.Total)
	})

	t.Run("CopiesFilesAndDirectories", func(t *testing.T) {
		dir := testDir(t)
		write(t, dir+"/it's.txt", "quoted")
		require.NoError(t, fs.Copy(t.Context(), sandbox.FileSystemCopyOptions{Source: dir + "/it's.txt", Destination: dir + "/copy.txt"}))
		require.Equal(t, "quoted", read(t, dir+"/copy.txt"))

		require.NoError(t, fs.WriteTree(t.Context(), sandbox.FileSystemWriteTreeOptions{
			Path:  dir + "/src",
			Files: map[string]string{"a.txt": "a", "d/b.txt": "b"},
		}))
		require.NoError(t, fs.Copy(t.Context(), sandbox.FileSystemCopyOptions{Source: dir + "/src", Destination: dir + "/dst"}))
		require.Equal(t, "b", read(t, dir+"/dst/d/b.txt"))
	})

	t.Run("CopyMissingSourceFails", func(t *testing.T) {
		dir := testDir(t)
		err := fs.Copy(t.Context(), sandbox.FileSystemCopyOptions{Source: dir + "/missing", Destination: dir + "/x"})
		copyErr := require.ErrorAs[*sandbox.FileSystemCopyError](t, err)
		require.Contains(t, copyErr.Process.Stderr, "missing")
	})

	t.Run("WriteTreeLeavesOtherFiles", func(t *testing.T) {
		dir := testDir(t)
		write(t, dir+"/keep.txt", "keep")
		require.NoError(t, fs.WriteTree(t.Context(), sandbox.FileSystemWriteTreeOptions{
			Path:  dir,
			Files: map[string]string{"a.txt": "a", "d/e/b.txt": "b"},
		}))
		require.Equal(t, "a", read(t, dir+"/a.txt"))
		require.Equal(t, "b", read(t, dir+"/d/e/b.txt"))
		require.Equal(t, "keep", read(t, dir+"/keep.txt"))
	})

	// Watches with opts and writes path until the watch reports an event for
	// it.
	watchUntilWritten := func(t *testing.T, opts sandbox.FileSystemWatchOptions, path string) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events := make(chan sandbox.FileSystemWatchEvent, 100)
		watchErr := make(chan error, 1)
		go func() {
			defer close(events)
			for event, err := range fs.Watch(ctx, opts) {
				if err != nil {
					watchErr <- err
					return
				}
				select {
				case events <- event:
				case <-ctx.Done():
					return
				}
			}
			watchErr <- nil
		}()
		// The server's watch starts at some unknown point after the request,
		// so a change made too early is missed. Rather than sleeping, this
		// repeats the change, each attempt a full round trip, until its event
		// arrives.
		var found *sandbox.FileSystemWatchEvent
		var unmatched []sandbox.FileSystemWatchEvent
		for attempt := 0; attempt < 20 && found == nil; attempt++ {
			write(t, path, fmt.Sprint(attempt))
		drain:
			for found == nil {
				select {
				case event, ok := <-events:
					if !ok {
						require.NoError(t, <-watchErr)
						t.Fatal("the watch ended before an event for the file")
					}
					if event.Path == path {
						found = &event
					} else {
						unmatched = append(unmatched, event)
					}
				default:
					break drain
				}
			}
		}
		require.True(t, found != nil, "no event for %s, only %v", path, unmatched)
		require.True(t, slices.Contains(found.Ops, sandbox.FileSystemWatchOpCreate) || slices.Contains(found.Ops, sandbox.FileSystemWatchOpWrite),
			"ops %v", found.Ops)
	}

	// The watch covers only the directory itself: in an earlier run, 20
	// writes to a file in a subdirectory produced no event for it.
	t.Run("WatchesDirectory", func(t *testing.T) {
		dir := testDir(t)
		watchUntilWritten(t, sandbox.FileSystemWatchOptions{Path: dir}, dir+"/top.txt")
	})

	t.Run("WatchesRecursively", func(t *testing.T) {
		dir := testDir(t)
		// The subdirectory exists before the watch, so the event shows the
		// watch covers it.
		write(t, dir+"/sub/existing.txt", "existing")
		watchUntilWritten(t, sandbox.FileSystemWatchOptions{Path: dir, Recursive: true}, dir+"/sub/nested.txt")
	})
}

// Every push starts a build on the server, and this suite runs on every CI
// push, so the suite pushes exactly one image and keeps its build small.
func TestE2EImagePushAndCreate(t *testing.T) {
	client := e2eClient(t)
	ctx := t.Context()
	imageName := uniqueName()
	sandboxName := uniqueName()
	sandboxCreated := false
	// Registered before the normal cleanup, so it stays registered until that
	// is done.
	cleanupOnTimeout(t, func(ctx context.Context) error {
		// The image cannot be deleted while a sandbox uses it.
		if err := deleteSandboxAndWait(ctx, client, sandboxName); err != nil {
			return fmt.Errorf("deleting sandbox %s: %w", sandboxName, err)
		}
		if _, err := client.Images().Delete(ctx, sandbox.ImageDeleteOptions{Name: imageName}); err != nil && !isNotFound(err) {
			return fmt.Errorf("deleting image %s: %w", imageName, err)
		}
		return nil
	})
	t.Cleanup(func() {
		// The image cannot be deleted while a sandbox uses it. Cleanup errors
		// are logged rather than failing, so they never hide the test's own
		// failure.
		ctx := context.Background()
		if sandboxCreated {
			if err := deleteSandboxAndWait(ctx, client, sandboxName); err != nil {
				t.Logf("cleanup of sandbox %s failed: %v", sandboxName, err)
			}
		}
		if _, err := client.Images().Delete(ctx, sandbox.ImageDeleteOptions{Name: imageName}); err != nil && !isNotFound(err) {
			t.Errorf("cleanup of image %s failed: %v", imageName, err)
		}
	})

	// A pullable base, since the default sandbox image name only resolves on
	// sandbox create, not in a build. The label makes each run's build
	// context unique: identical pushes share one build on the server, which
	// links their images so none can be deleted before the others, and CI
	// runs this concurrently.
	// The sandbox API binary and entrypoint come from the builder's
	// injection.
	builder := sandbox.NewImageBuilder("debian:bookworm-slim").
		Label(map[string]string{"e2e-image": imageName}).
		AddFile("/hello.txt", []byte("hello from the image")).
		RunCommands("echo built by RUN > /run.txt")
	dockerfile, err := builder.Dockerfile()
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(dockerfile,
		"COPY --from=docker.io/baseten/sandbox:main /sandbox-api /usr/local/bin/sandbox-api\n"+
			`ENTRYPOINT ["/usr/local/bin/sandbox-api"]`+"\n"), "no injected lines in %s", dockerfile)
	pushed, err := client.Images().Push(ctx, sandbox.ImagePushOptions{Name: imageName, SourceBuilder: builder})
	require.NoError(t, err)
	require.Equal(t, imageName, pushed.Name)
	require.Equal(t, sandbox.ImageStatusBuilt, pushed.Status)

	info, err := client.Images().GetInfo(ctx, sandbox.ImageGetInfoOptions{Name: imageName})
	require.NoError(t, err)
	require.Equal(t, sandbox.ImageStatusBuilt, info.Status)
	require.True(t, info.TagCount > 0, "no tags")
	var listed []string
	for image, err := range client.Images().List(ctx, sandbox.ImageListOptions{NamePrefix: imageName}) {
		require.NoError(t, err)
		listed = append(listed, image.Name)
	}
	require.Equal(t, imageName, strings.Join(listed, ","))
	// The tag list is eventually consistent, so right after a build it can
	// briefly have fewer tags than the image.
	require.Eventually(t, 30*time.Second, 200*time.Millisecond, func(attempt require.T) {
		tags := 0
		for _, err := range client.Images().ListTags(ctx, sandbox.ImageListTagsOptions{Name: imageName}) {
			require.NoError(t, err)
			tags++
		}
		require.Equal(attempt, info.TagCount, tags)
	})

	sandboxCreated = true
	_, err = client.Create(ctx, sandbox.CreateOptions{
		Name:   sandboxName,
		Image:  imageName + ":latest",
		Region: e2eRegion,
		Labels: e2eLabels,
	})
	require.NoError(t, err)
	_, err = waitDeployed(ctx, client, sandboxName)
	require.NoError(t, err)
	sb, err := client.Get(ctx, sandbox.GetOptions{Name: sandboxName})
	require.NoError(t, err)
	exec := func(command string) *sandbox.ProcessInfo {
		t.Helper()
		process, err := sb.Process().Exec(ctx, sandbox.ProcessExecOptions{Command: command, WaitForCompletion: true})
		require.NoError(t, err)
		return process
	}
	for path, want := range map[string]string{"/hello.txt": "hello from the image", "/run.txt": "built by RUN\n"} {
		content, err := sb.FS().Read(ctx, sandbox.FileSystemReadOptions{Path: path})
		require.NoError(t, err)
		require.Equal(t, want, content)
	}
	// The copied binary is where the copy put it, and runs as the entrypoint,
	// which is what answers these calls at all.
	require.Equal(t, 0, exec("test -x /usr/local/bin/sandbox-api").ExitCode)
	require.Regexp(t, `^/usr/local/bin/sandbox-api\b`, exec(`tr '\0' ' ' < /proc/1/cmdline`).Stdout)

	// Not checked for content: some builds have no logs on the server, even
	// days later, so only the order is asserted.
	logs, err := client.Images().Logs(ctx, sandbox.ImageLogsOptions{Name: imageName})
	require.NoError(t, err)
	for i := 1; i < len(logs); i++ {
		require.False(t, logs[i].Timestamp.Before(logs[i-1].Timestamp), "log lines out of order at %d", i)
	}
}

// previewServer answers every GET with "hello " plus the X-E2E-Request header
// it received, so a test can see the headers a preview adds to requests.
const previewServer = `import http.server
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = ("hello " + self.headers.get("X-E2E-Request", "")).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
http.server.ThreadingHTTPServer(("0.0.0.0", 8123), Handler).serve_forever()
`

func TestE2EPreview(t *testing.T) {
	sb := sharedSandboxHandle(t)
	previews := sb.Previews()
	started := time.Now()

	dir := "/tmp/e2e-preview/" + uniqueName()
	require.NoError(t, sb.FS().Mkdir(t.Context(), sandbox.FileSystemMkdirOptions{Path: dir}))
	require.NoError(t, sb.FS().Write(t.Context(), sandbox.FileSystemWriteOptions{Path: dir + "/server.py", Content: previewServer}))
	startProcess(t, sb, sandbox.ProcessExecOptions{Command: "python3 server.py", WorkingDir: dir, WaitForPorts: []int{8123}})

	name := uniqueName()
	t.Cleanup(func() { _, _ = previews.Delete(context.Background(), sandbox.PreviewDeleteOptions{Name: name}) })
	created, err := previews.Create(t.Context(), sandbox.PreviewCreateOptions{
		Port:            8123,
		Name:            name,
		ResponseHeaders: map[string]string{"X-E2E-Response": "added"},
		RequestHeaders:  map[string]string{"X-E2E-Request": "injected"},
		TTL:             time.Hour,
	})
	require.NoError(t, err)
	require.Equal(t, name, created.Name)
	require.Equal(t, 8123, created.Port)
	require.True(t, strings.HasPrefix(created.URL, "https://"), "URL %q", created.URL)
	require.False(t, created.Public, "private by default")
	requireWithinRun(t, "created_at", started, created.CreatedAt)
	// The TTL counts from the request, so expires_at is an hour after it.
	expiresAfter := created.ExpiresAt.Add(-time.Hour)
	require.True(t, !expiresAfter.Before(started.Add(-e2eClockSkew)) && !expiresAfter.After(time.Now().Add(e2eClockSkew)),
		"expires_at %v is not an hour after the request", created.ExpiresAt)

	t.Run("GetInfoMasksRequestHeaders", func(t *testing.T) {
		info, err := previews.GetInfo(t.Context(), sandbox.PreviewGetInfoOptions{Name: name})
		require.NoError(t, err)
		require.Equal(t, created.URL, info.URL)
		require.MapEqual(t, info.RequestHeaders, "X-E2E-Request", "****")
		require.MapEqual(t, info.ResponseHeaders, "X-E2E-Response", "added")
	})

	t.Run("ListIncludesPreview", func(t *testing.T) {
		var names []string
		for info, err := range previews.List(t.Context(), sandbox.PreviewListOptions{}) {
			require.NoError(t, err)
			names = append(names, info.Name)
		}
		require.True(t, contains(names, name), "%s not in %v", name, names)
	})

	t.Run("CreateIfNotExistsReturnsExisting", func(t *testing.T) {
		existing, err := previews.Create(t.Context(), sandbox.PreviewCreateOptions{Port: 8123, Name: name, CreateIfNotExists: true, Public: true})
		require.NoError(t, err)
		require.Equal(t, created.URL, existing.URL)
		require.False(t, existing.Public, "existing configuration kept")
	})

	t.Run("PrivateNeedsToken", func(t *testing.T) {
		rejected := func(status int, _ string) bool {
			return status == http.StatusUnauthorized || status == http.StatusForbidden
		}
		fetchPreview(t, created.URL, "rejected without a token", rejected)

		// A token cannot outlive its preview, which expires an hour after creation.
		token, err := previews.CreateToken(t.Context(), sandbox.PreviewCreateTokenOptions{PreviewName: name, ExpiresAt: time.Now().Add(45 * time.Minute)})
		require.NoError(t, err)
		require.False(t, token.Expired, "new token not expired")
		// The server may not find the token just created yet, so the result may
		// be that token or a new one, either valid at least as long as asked.
		reusedUntil := time.Now().Add(30 * time.Minute)
		reused, err := previews.CreateToken(t.Context(), sandbox.PreviewCreateTokenOptions{
			PreviewName: name, ExpiresAt: reusedUntil, CreateIfNotExists: true,
		})
		require.NoError(t, err)
		require.False(t, reused.Expired, "reused token not expired")
		require.False(t, reused.ExpiresAt.Before(reusedUntil.Add(-e2eClockSkew)), "reused token expires at %v, before %v", reused.ExpiresAt, reusedUntil)

		var tokenNames []string
		for info, err := range previews.ListTokens(t.Context(), sandbox.PreviewListTokensOptions{PreviewName: name}) {
			require.NoError(t, err)
			tokenNames = append(tokenNames, info.Name)
		}
		require.True(t, contains(tokenNames, token.Name), "%s not in %v", token.Name, tokenNames)
		require.True(t, contains(tokenNames, reused.Name), "%s not in %v", reused.Name, tokenNames)

		// The preview adds its response header, and the app sees the request
		// header the preview adds.
		withToken := created.URL + "?preview_token=" + token.Token
		header, _ := fetchPreview(t, withToken, "served with the token and the request header", func(status int, body string) bool {
			return status == http.StatusOK && body == "hello injected"
		})
		require.Equal(t, "added", header.Get("X-E2E-Response"))

		require.NoError(t, previews.DeleteToken(t.Context(), sandbox.PreviewDeleteTokenOptions{PreviewName: name, TokenName: token.Name}))
		fetchPreview(t, withToken, "rejected with the revoked token", rejected)
	})

	t.Run("UpdateToPublic", func(t *testing.T) {
		public := true
		updated, err := previews.Update(t.Context(), sandbox.PreviewUpdateOptions{
			Name:           name,
			Public:         &public,
			RequestHeaders: map[string]string{},
		})
		require.NoError(t, err)
		require.True(t, updated.Public, "now public")
		require.Equal(t, created.URL, updated.URL)
		require.Equal(t, 0, len(updated.RequestHeaders))
		require.MapEqual(t, updated.ResponseHeaders, "X-E2E-Response", "added")

		// Served without a token.
		// TODO: Also require body == "hello " once the server stops adding
		// request headers cleared with an empty map; it still adds them.
		fetchPreview(t, created.URL, "served without a token", func(status int, _ string) bool {
			return status == http.StatusOK
		})

		// A public preview has no tokens, so listing them is rejected.
		yielded := 0
		for _, err := range previews.ListTokens(t.Context(), sandbox.PreviewListTokensOptions{PreviewName: name}) {
			yielded++
			apiErr := require.ErrorAs[*sandbox.APIError](t, err)
			require.Equal(t, http.StatusBadRequest, apiErr.Status)
		}
		require.Equal(t, 1, yielded)
	})

	t.Run("Delete", func(t *testing.T) {
		deleted, err := previews.Delete(t.Context(), sandbox.PreviewDeleteOptions{Name: name})
		require.NoError(t, err)
		require.True(t, deleted.Status == sandbox.PreviewStatusDeleting || deleted.Status == sandbox.PreviewStatusTerminated,
			"deleted preview status %s", deleted.Status)
		fetchPreview(t, created.URL, "no longer served", func(status int, _ string) bool { return status != http.StatusOK })
	})
}

// webhookReceiver stores the last POST's body and signature header in the
// directory it is formatted with, the body last and renamed into place, so a
// reader that sees the body also sees its signature. Formatted with the
// directory and port.
const webhookReceiver = `import http.server, os
class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        with open("%[1]s/signature", "w") as f:
            f.write(self.headers.get("X-BASETEN-SIGNATURE", ""))
        with open("%[1]s/body.tmp", "wb") as f:
            f.write(body)
        os.rename("%[1]s/body.tmp", "%[1]s/body")
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()
http.server.ThreadingHTTPServer(("0.0.0.0", %[2]d), Handler).serve_forever()
`

// e2eWebhookDeliveryWait bounds the wait for an exit webhook to arrive, which
// has taken a few seconds.
const e2eWebhookDeliveryWait = 30 * time.Second

// A process in one sandbox posts its exit webhook to a receiver in another,
// through a public preview, so the webhook takes the real network path.
func TestE2EProcessExitWebhook(t *testing.T) {
	client := e2eClient(t)
	receiver := sharedSandboxHandle(t)
	ctx := t.Context()
	const port = 8125
	dir := "/tmp/e2e-webhook/" + uniqueName()
	secretBytes := make([]byte, 32)
	rand.Read(secretBytes)
	secret := hex.EncodeToString(secretBytes)

	require.NoError(t, receiver.FS().Mkdir(ctx, sandbox.FileSystemMkdirOptions{Path: dir}))
	require.NoError(t, receiver.FS().Write(ctx, sandbox.FileSystemWriteOptions{
		Path: dir + "/server.py", Content: fmt.Sprintf(webhookReceiver, dir, port),
	}))
	startProcess(t, receiver, sandbox.ProcessExecOptions{Command: "python3 server.py", WorkingDir: dir, WaitForPorts: []int{port}})
	previewName := uniqueName()
	t.Cleanup(func() {
		_, _ = receiver.Previews().Delete(context.Background(), sandbox.PreviewDeleteOptions{Name: previewName})
	})
	preview, err := receiver.Previews().Create(ctx, sandbox.PreviewCreateOptions{Port: port, Name: previewName, Public: true})
	require.NoError(t, err)

	senderName := uniqueName()
	t.Logf("webhook sender sandbox %s", senderName)
	cleanupOnTimeout(t, func(ctx context.Context) error {
		return deleteSandboxAndWait(ctx, client, senderName)
	})
	t.Cleanup(func() {
		// Logged rather than failing, so cleanup never hides the test's own
		// failure.
		if _, err := client.Delete(context.Background(), sandbox.DeleteOptions{Name: senderName}); err != nil && !isNotFound(err) {
			t.Logf("cleanup of sandbox %s failed: %v", senderName, err)
		}
	})
	created, err := client.Create(ctx, sandbox.CreateOptions{Name: senderName, Region: e2eRegion, Labels: e2eLabels})
	require.NoError(t, err)
	_, err = waitDeployed(ctx, client, senderName)
	require.NoError(t, err)

	processName := uniqueName()
	exited, err := created.Sandbox.Process().Exec(ctx, sandbox.ProcessExecOptions{
		Command:           "exit 3",
		Name:              processName,
		CallbackURL:       preview.URL,
		CallbackSecret:    secret,
		WaitForCompletion: true,
	})
	require.NoError(t, err)
	require.Equal(t, 3, exited.ExitCode)

	// The sandbox sends the webhook once the process ends, retrying while the
	// preview starts serving.
	var body []byte
	elapsed := require.Eventually(t, e2eWebhookDeliveryWait, time.Second, func(attempt require.T) {
		body, err = receiver.FS().ReadBytes(ctx, sandbox.FileSystemReadBytesOptions{Path: dir + "/body"})
		require.NoError(attempt, err)
	})
	t.Logf("webhook arrived %v after the process exited", elapsed)
	signature, err := receiver.FS().Read(ctx, sandbox.FileSystemReadOptions{Path: dir + "/signature"})
	require.NoError(t, err)
	require.True(t, signature != "", "webhook has no %s header", sandbox.WebhookSignatureHeader)

	event, err := sandbox.VerifyProcessWebhookEvent(sandbox.VerifyProcessWebhookEventOptions{
		Body: body, Signature: signature, Secret: secret,
	})
	require.NoError(t, err)
	exitedEvent, err := event.AsProcessExitedEvent()
	require.NoError(t, err)
	require.Equal(t, processName, exitedEvent.Name)
	require.Equal(t, 3, exitedEvent.ExitCode)
	require.Equal(t, "failed", string(exitedEvent.Status))

	_, err = sandbox.VerifyProcessWebhookEvent(sandbox.VerifyProcessWebhookEventOptions{
		Body: body, Signature: signature, Secret: strings.Repeat("x", 64),
	})
	require.ErrorAs[*sandbox.WebhookError](t, err)
}

// headerRecorder writes the X-E2E-Injected header of the last GET to the
// directory it is formatted with, renamed into place so a reader never sees a
// partial write. Formatted with the directory and port.
const headerRecorder = `import http.server, os
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open("%[1]s/header.tmp", "w") as f:
            f.write(self.headers.get("X-E2E-Injected", ""))
        os.rename("%[1]s/header.tmp", "%[1]s/header")
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()
http.server.ThreadingHTTPServer(("0.0.0.0", %[2]d), Handler).serve_forever()
`

// proxyFetch GETs the URL it is given through the sandbox's proxy, retrying
// while a new preview starts serving, and prints the final status.
const proxyFetch = `import sys, time, urllib.error, urllib.request
for attempt in range(20):
    try:
        print(urllib.request.urlopen(sys.argv[1], timeout=10).status)
        break
    except (urllib.error.URLError, OSError) as error:
        print(error, file=sys.stderr)
        time.sleep(1)
`

// A sandbox whose firewall sends all egress through the proxy calls a server
// in another sandbox, through a public preview, and the proxy injects a
// secret header the calling sandbox never holds.
func TestE2ENetworkProxyInjectsSecretHeader(t *testing.T) {
	client := e2eClient(t)
	receiver := sharedSandboxHandle(t)
	ctx := t.Context()
	const port = 8126
	dir := "/tmp/e2e-proxy/" + uniqueName()
	secretBytes := make([]byte, 16)
	rand.Read(secretBytes)
	secret := hex.EncodeToString(secretBytes)

	require.NoError(t, receiver.FS().Mkdir(ctx, sandbox.FileSystemMkdirOptions{Path: dir}))
	require.NoError(t, receiver.FS().Write(ctx, sandbox.FileSystemWriteOptions{
		Path: dir + "/server.py", Content: fmt.Sprintf(headerRecorder, dir, port),
	}))
	startProcess(t, receiver, sandbox.ProcessExecOptions{Command: "python3 server.py", WorkingDir: dir, WaitForPorts: []int{port}})
	previewName := uniqueName()
	t.Cleanup(func() {
		_, _ = receiver.Previews().Delete(context.Background(), sandbox.PreviewDeleteOptions{Name: previewName})
	})
	preview, err := receiver.Previews().Create(ctx, sandbox.PreviewCreateOptions{Port: port, Name: previewName, Public: true})
	require.NoError(t, err)
	previewURL, err := url.Parse(preview.URL)
	require.NoError(t, err)
	host := previewURL.Hostname()

	network := &sandbox.Network{
		Firewall: &sandbox.NetworkFirewall{Rulesets: []sandbox.NetworkFirewallRuleset{sandbox.NetworkFirewallRulesetProxy}},
		Proxy: &sandbox.NetworkProxy{
			AllowedDomains: []string{host},
			Routing: []sandbox.NetworkProxyRoutingRule{{
				Destinations: []string{host},
				Headers:      map[string]string{"X-E2E-Injected": "{{SECRET:e2e}}"},
				Secrets:      map[string]string{"e2e": secret},
			}},
		},
	}
	senderName := uniqueName()
	t.Logf("proxied sender sandbox %s", senderName)
	cleanupOnTimeout(t, func(ctx context.Context) error {
		return deleteSandboxAndWait(ctx, client, senderName)
	})
	t.Cleanup(func() {
		// Logged rather than failing, so cleanup never hides the test's own
		// failure.
		if _, err := client.Delete(context.Background(), sandbox.DeleteOptions{Name: senderName}); err != nil && !isNotFound(err) {
			t.Logf("cleanup of sandbox %s failed: %v", senderName, err)
		}
	})
	created, err := client.Create(ctx, sandbox.CreateOptions{
		Name: senderName, Region: e2eRegion, Labels: e2eLabels, Network: network,
	})
	require.NoError(t, err)
	info, err := waitDeployed(ctx, client, senderName)
	require.NoError(t, err)
	require.NotNil(t, info.Network)
	require.Len(t, info.Network.Proxy.Routing, 1)
	require.True(t, len(info.Network.Proxy.Routing[0].Secrets) == 0, "secrets are never returned")
	require.True(t, maps.Equal(network.Proxy.Routing[0].Headers, info.Network.Proxy.Routing[0].Headers),
		"headers read back as %v", info.Network.Proxy.Routing[0].Headers)

	fetched, err := created.Sandbox.Process().Exec(ctx, sandbox.ProcessExecOptions{
		Command:           "python3 -c '" + proxyFetch + "' " + preview.URL,
		WaitForCompletion: true,
	})
	require.NoError(t, err)
	require.True(t, strings.TrimSpace(fetched.Stdout) == "200", "fetch printed %q, stderr: %s", fetched.Stdout, fetched.Stderr)
	header, err := receiver.FS().Read(ctx, sandbox.FileSystemReadOptions{Path: dir + "/header"})
	require.NoError(t, err)
	require.Equal(t, secret, header)
}

// fetchPreview GETs a preview URL until accept takes the status and body, and
// returns the accepted response's header and body. The edge applies preview
// changes shortly after the API returns, so other responses and connection
// errors are retried, but only for a few seconds. want describes the accepted
// outcome.
func fetchPreview(t *testing.T, url, want string, accept func(status int, body string) bool) (http.Header, string) {
	t.Helper()
	// No cookie jar, so the cookie a token request sets never stands in for
	// the token.
	client := &http.Client{Timeout: 10 * time.Second}
	deadline := time.Now().Add(3 * time.Second)
	for {
		var last string
		resp, err := client.Get(url)
		if err != nil {
			last = err.Error()
		} else {
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			if accept(resp.StatusCode, string(body)) {
				return resp.Header, string(body)
			}
			last = fmt.Sprintf("status %d: %s", resp.StatusCode, body)
		}
		if time.Now().After(deadline) {
			t.Fatalf("preview %s: want %s, got %s", url, want, last)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func deleteSandboxAndWait(ctx context.Context, client *sandbox.Client, name string) error {
	if _, err := client.Delete(ctx, sandbox.DeleteOptions{Name: name}); err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	// Short enough to fit, with the other cleanups, within timeoutCleanupMargin.
	deadline := time.Now().Add(30 * time.Second)
	for {
		info, err := client.GetInfo(ctx, sandbox.GetInfoOptions{Name: name})
		if isNotFound(err) {
			return nil
		} else if err != nil {
			return err
		}
		// A deleted sandbox stays listed as TERMINATED rather than
		// disappearing.
		if info.Status == sandbox.StatusTerminated {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("sandbox %s is still %s", name, info.Status)
		}
		time.Sleep(2 * time.Second)
	}
}

func isNotFound(err error) bool {
	var apiErr *sandbox.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

func labelKeys(labels map[string]string) []string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	return keys
}

// debugClient logs each request and its response as one entry, once the
// response body is done. The body is not held back from the caller, so
// streams still stream.
type debugClient struct{}

func (debugClient) Do(req *http.Request) (*http.Response, error) {
	var requestBody []byte
	if req.Body != nil {
		requestBody, _ = io.ReadAll(req.Body)
		req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(requestBody))
	}
	headers := req.Header.Clone()
	if headers.Get("Authorization") != "" {
		headers.Set("Authorization", "<masked>")
	}
	started := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("%s %s request=%s %s failed after %v: %v", req.Method, req.URL, headers, requestBody, time.Since(started), err)
		return nil, err
	}
	// The token exchange's response body is the minted token.
	masked := req.URL.Path == "/v1/token"
	resp.Body = &loggedBody{
		ReadCloser: resp.Body,
		masked:     masked,
		log: func(body string) {
			log.Printf("%s %s request=%s %s response=%d %v %v %s",
				req.Method, req.URL, headers, requestBody, resp.StatusCode, time.Since(started), resp.Header, body)
		},
	}
	return resp, nil
}

// loggedBody passes a response body through, keeping a copy to log on close.
type loggedBody struct {
	io.ReadCloser
	masked bool
	log    func(string)
	copy   bytes.Buffer
	once   sync.Once
}

func (b *loggedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.copy.Write(p[:n])
	return n, err
}

func (b *loggedBody) Close() error {
	b.once.Do(func() {
		if b.masked {
			b.log("<masked>")
		} else {
			b.log(b.copy.String())
		}
	})
	return b.ReadCloser.Close()
}

// Bounds on a snapshot becoming ready and on a restored sandbox serving the
// snapshot's files. On staging a small sandbox's snapshot is ready and its
// restore served within a second.
const (
	e2eSnapshotWait = 2 * time.Minute
	e2eSnapshotPoll = time.Second
)

// Bound on archiving or unarchiving finishing. Each took about 5 seconds for
// a small sandbox on staging.
const (
	e2eArchiveWait = 3 * time.Minute
	e2eArchivePoll = 2 * time.Second
)

// Bound on a one-time schedule running after its delay. On staging the
// scheduler fired within about a minute of the set time.
const (
	e2eScheduleRunWait = 150 * time.Second
	e2eScheduleRunPoll = 2 * time.Second
)

// createOwnSandbox creates a sandbox for one test, deleting it when the test
// ends, or before -timeout if the run nears it. Cleanup is registered before
// the create, so even a partial create is removed. With fork set, the sandbox
// is forked instead of created.
func createOwnSandbox(t *testing.T, client *sandbox.Client, name string, fork *sandbox.ForkOptions) *sandbox.CreateResult {
	t.Helper()
	cleanupOnTimeout(t, func(ctx context.Context) error {
		return deleteSandboxAndWait(ctx, client, name)
	})
	t.Cleanup(func() {
		// Logged rather than failing, so cleanup never hides the test's own
		// failure.
		if _, err := client.Delete(context.Background(), sandbox.DeleteOptions{Name: name}); err != nil && !isNotFound(err) {
			t.Logf("cleanup of sandbox %s failed: %v", name, err)
		}
	})
	var created *sandbox.CreateResult
	var err error
	if fork != nil {
		fork.Name = name
		created, err = client.Fork(t.Context(), *fork)
	} else {
		created, err = client.Create(t.Context(), sandbox.CreateOptions{Name: name, Region: e2eRegion, Labels: e2eLabels})
	}
	require.NoError(t, err)
	require.Equal(t, name, created.Name())
	_, err = waitDeployed(t.Context(), client, name)
	require.NoError(t, err)
	return created
}

func readE2EFile(t require.T, sb *sandbox.Sandbox, path string) string {
	t.Helper()
	content, err := sb.FS().Read(context.Background(), sandbox.FileSystemReadOptions{Path: path})
	require.NoError(t, err)
	return content
}

func TestE2ESnapshot(t *testing.T) {
	client := e2eClient(t)
	ctx := t.Context()
	started := time.Now()
	const file = "/tmp/e2e-snapshot.txt"
	sourceName, liveForkName, snapshotForkName := uniqueName(), uniqueName(), uniqueName()
	snapshotName := "snap-" + uniqueName()
	t.Logf("sandbox %s, forks %s and %s", sourceName, liveForkName, snapshotForkName)

	// Uses its own sandbox, since a restore replaces the sandbox's state.
	source := createOwnSandbox(t, client, sourceName, nil)
	require.NoError(t, source.FS().Write(ctx, sandbox.FileSystemWriteOptions{Path: file, Content: "before"}))

	// Deleted by name if the run nears -timeout, since that skips t.Cleanup
	// and deleting the sandboxes leaves their snapshots. Registered after the
	// source sandbox, so it runs before the source is deleted (most recent
	// first) and the name still resolves among its snapshots.
	cleanupOnTimeout(t, func(ctx context.Context) error {
		if err := source.Snapshots().Delete(ctx, sandbox.SandboxSnapshotDeleteOptions{ID: snapshotName}); err != nil && !isNotFound(err) {
			return err
		}
		return nil
	})
	created, err := source.Snapshots().Create(ctx, sandbox.SandboxSnapshotCreateOptions{Name: snapshotName})
	require.NoError(t, err)
	// Registered after the create, since its ID is only known then; the
	// sandboxes' cleanups do not remove it.
	t.Cleanup(func() {
		if err := client.Snapshots().Delete(context.Background(), sandbox.SnapshotDeleteOptions{ID: created.ID}); err != nil && !isNotFound(err) {
			t.Logf("cleanup of snapshot %s failed: %v", created.ID, err)
		}
	})
	require.Equal(t, snapshotName, created.Name)
	require.Equal(t, sourceName, created.SandboxName)
	require.False(t, created.SandboxDeleted, "sandbox not deleted")
	requireWithinRun(t, "snapshot createdAt", started, created.CreatedAt)
	elapsed := require.Eventually(t, e2eSnapshotWait, e2eSnapshotPoll, func(attempt require.T) {
		info, err := client.Snapshots().GetInfo(ctx, sandbox.SnapshotGetInfoOptions{ID: created.ID})
		require.NoError(t, err)
		require.NotEqual(t, sandbox.SnapshotStatusFailed, info.Status)
		require.Equal(attempt, sandbox.SnapshotStatusReady, info.Status)
		require.Equal(t, e2eRegion, info.Region)
	})
	t.Logf("snapshot ready %v after create returned", elapsed)

	ofSandbox, err := source.Snapshots().List(ctx, sandbox.SandboxSnapshotListOptions{})
	require.NoError(t, err)
	require.Len(t, ofSandbox, 1)
	require.Equal(t, created.ID, ofSandbox[0].ID)
	// The team list is newest first, so the new snapshot comes early.
	inTeam := false
	for listed, err := range client.Snapshots().List(ctx, sandbox.SnapshotListOptions{}) {
		require.NoError(t, err)
		if listed.ID == created.ID {
			inTeam = true
			break
		}
	}
	require.True(t, inTeam, "snapshot %s not in the team list", created.ID)

	// Changed after the snapshot, so each fork shows which state it copied.
	require.NoError(t, source.FS().Write(ctx, sandbox.FileSystemWriteOptions{Path: file, Content: "after"}))

	liveLabels := mergeLabels(e2eLabels, map[string]string{"fork": "live"})
	liveFork := createOwnSandbox(t, client, liveForkName, &sandbox.ForkOptions{
		SourceName: sourceName,
		Labels:     liveLabels,
		Envs:       map[string]sandbox.EnvValue{"E2E_FORK": {Value: "live", NonSecret: true}},
	})
	require.MapEqual(t, liveFork.Info.Labels, "fork", "live")
	require.Equal(t, "after", readE2EFile(t, liveFork.Sandbox, file))
	printed, err := liveFork.Process().Exec(ctx, sandbox.ProcessExecOptions{Command: "printenv E2E_FORK", WaitForCompletion: true})
	require.NoError(t, err)
	require.Equal(t, "live", strings.TrimSpace(printed.Stdout))

	snapshotFork := createOwnSandbox(t, client, snapshotForkName, &sandbox.ForkOptions{SnapshotID: created.ID, Labels: e2eLabels})
	require.Equal(t, "before", readE2EFile(t, snapshotFork.Sandbox, file))

	// By name, which the result resolves to the ID.
	restored, err := source.Snapshots().Restore(ctx, sandbox.SandboxSnapshotRestoreOptions{ID: snapshotName})
	require.NoError(t, err)
	require.Equal(t, created.ID, restored.ID)
	require.Equal(t, sourceName, restored.SandboxName)
	elapsed = require.Eventually(t, e2eSnapshotWait, e2eSnapshotPoll, func(attempt require.T) {
		// The sandbox is unreachable while its instance is replaced, so read
		// errors are retried.
		require.Equal(attempt, "before", readE2EFile(attempt, source.Sandbox, file))
	})
	t.Logf("restored sandbox served the snapshot's file %v after restore returned", elapsed)

	// Forks keep running without the snapshot.
	require.NoError(t, source.Snapshots().Delete(ctx, sandbox.SandboxSnapshotDeleteOptions{ID: snapshotName}))
	_, err = client.Snapshots().GetInfo(ctx, sandbox.SnapshotGetInfoOptions{ID: created.ID})
	require.Equal(t, http.StatusNotFound, apiErrorStatus(err))
	require.Equal(t, "before", readE2EFile(t, snapshotFork.Sandbox, file))
}

func TestE2EArchive(t *testing.T) {
	client := e2eClient(t)
	ctx := t.Context()
	// Not under /tmp, which the sandbox empties when it starts again.
	const file = "/root/e2e-archive.txt"
	name := uniqueName()
	t.Logf("sandbox %s", name)
	created := createOwnSandbox(t, client, name, nil)
	require.NoError(t, created.FS().Write(ctx, sandbox.FileSystemWriteOptions{Path: file, Content: "kept"}))

	archiving, err := client.Archive(ctx, sandbox.ArchiveOptions{Name: name})
	require.NoError(t, err)
	require.Equal(t, name, archiving.Name)
	require.Equal(t, sandbox.StatusArchiving, archiving.Status)
	waitE2EStatus(t, client, name, sandbox.StatusArchived)

	// Archiving again is refused while the sandbox is archived.
	_, err = client.Archive(ctx, sandbox.ArchiveOptions{Name: name})
	require.Equal(t, http.StatusConflict, apiErrorStatus(err))

	unarchiving, err := client.Unarchive(ctx, sandbox.UnarchiveOptions{Name: name})
	require.NoError(t, err)
	require.Equal(t, sandbox.StatusUnarchiving, unarchiving.Status)
	waitE2EStatus(t, client, name, sandbox.StatusDeployed)
	require.Equal(t, "kept", readE2EFile(t, created.Sandbox, file))
}

// waitE2EStatus polls until the sandbox has the status. Reading the sandbox is
// what moves an unarchive along, so the client's key must be able to write
// sandboxes.
func waitE2EStatus(t *testing.T, client *sandbox.Client, name string, status sandbox.Status) {
	t.Helper()
	elapsed := require.Eventually(t, e2eArchiveWait, e2eArchivePoll, func(attempt require.T) {
		info, err := client.GetInfo(t.Context(), sandbox.GetInfoOptions{Name: name})
		require.NoError(t, err)
		require.NotEqual(t, sandbox.StatusFailed, info.Status)
		require.Equal(attempt, status, info.Status)
	})
	t.Logf("sandbox %s %s %v after the call", name, status, elapsed)
}

func TestE2ESchedule(t *testing.T) {
	sb := sharedSandboxHandle(t)
	schedules := sb.Schedules()
	ctx := t.Context()
	started := time.Now()
	// Deletes a schedule after the test, unless the test already did or, for
	// a one-time schedule, the server removed it after its run.
	deleteAfterTest := func(id string) {
		t.Cleanup(func() {
			if _, err := schedules.Delete(context.Background(), sandbox.ScheduleDeleteOptions{ID: id}); err != nil && !isNotFound(err) {
				t.Logf("cleanup of schedule %s failed: %v", id, err)
			}
		})
	}

	t.Run("CRUD", func(t *testing.T) {
		// Once a year, so it never runs during the test.
		created, err := schedules.Create(ctx, sandbox.ScheduleCreateOptions{
			Trigger: sandbox.ScheduleTrigger{Type: sandbox.ScheduleTriggerTypeCron, Expression: "0 0 1 1 *"},
			Input: sandbox.ScheduleInput{
				Command: "echo scheduled",
				Name:    uniqueName(),
				Envs:    map[string]sandbox.EnvValue{"E2E_SCHEDULE": {Value: "secret", NonSecret: true}},
				Timeout: time.Minute,
			},
			MaxExecutionsRetained: 5,
		})
		require.NoError(t, err)
		deleteAfterTest(created.ID)
		require.Equal(t, sandbox.ScheduleTriggerTypeCron, created.Trigger.Type)
		require.Equal(t, "0 0 1 1 *", created.Trigger.Expression)
		// Schedule variables are always stored secret, whatever was sent.
		require.MapEqual(t, created.Input.Envs, "E2E_SCHEDULE", sandbox.EnvValue{Value: "****"})
		require.Equal(t, time.Minute, created.Input.Timeout)
		require.Equal(t, 5, created.MaxExecutionsRetained)
		requireWithinRun(t, "schedule createdAt", started, created.CreatedAt)
		requireWithinRun(t, "schedule updatedAt", started, created.UpdatedAt)

		got, err := schedules.GetInfo(ctx, sandbox.ScheduleGetInfoOptions{ID: created.ID})
		require.NoError(t, err)
		require.Equal(t, created.Input.Command, got.Input.Command)

		found := false
		for listed, err := range schedules.List(ctx, sandbox.ScheduleListOptions{}) {
			require.NoError(t, err)
			found = found || listed.ID == created.ID
		}
		require.True(t, found, "schedule %s not listed", created.ID)

		updated, err := schedules.Update(ctx, sandbox.ScheduleUpdateOptions{
			ID:      created.ID,
			Trigger: &sandbox.ScheduleTrigger{Type: sandbox.ScheduleTriggerTypeCron, Expression: "0 0 2 1 *"},
		})
		require.NoError(t, err)
		require.Equal(t, "0 0 2 1 *", updated.Trigger.Expression)
		// Unset fields stay unchanged.
		require.Equal(t, 5, updated.MaxExecutionsRetained)
		require.Equal(t, created.Input.Command, updated.Input.Command)

		deleted, err := schedules.Delete(ctx, sandbox.ScheduleDeleteOptions{ID: created.ID})
		require.NoError(t, err)
		require.Equal(t, created.ID, deleted.ID)
		_, err = schedules.GetInfo(ctx, sandbox.ScheduleGetInfoOptions{ID: created.ID})
		require.Equal(t, http.StatusNotFound, apiErrorStatus(err))
	})

	t.Run("SleepRuns", func(t *testing.T) {
		processName := uniqueName()
		created, err := schedules.Create(ctx, sandbox.ScheduleCreateOptions{
			Trigger: sandbox.ScheduleTrigger{Type: sandbox.ScheduleTriggerTypeSleep, After: 5 * time.Second},
			Input:   sandbox.ScheduleInput{Command: "echo scheduled", Name: processName},
		})
		require.NoError(t, err)
		deleteAfterTest(created.ID)
		// Stored as the time it resolves to.
		require.Equal(t, sandbox.ScheduleTriggerTypeAt, created.Trigger.Type)
		requireWithinRun(t, "SLEEP trigger time", started, created.Trigger.At)

		var execution *sandbox.ScheduleExecutionInfo
		elapsed := require.Eventually(t, e2eScheduleRunWait, e2eScheduleRunPoll, func(attempt require.T) {
			execution = nil
			for listed, err := range schedules.ListExecutions(ctx, sandbox.ScheduleListExecutionsOptions{ScheduleID: created.ID}) {
				require.NoError(t, err)
				execution = listed
				break
			}
			require.True(attempt, execution != nil, "schedule %s has not run", created.ID)
		})
		t.Logf("schedule ran %v after create returned", elapsed)
		require.Equal(t, created.ID, execution.ScheduleID)
		require.Equal(t, sandbox.ScheduleExecutionStatusSucceeded, execution.Status)
		require.True(t, strings.HasPrefix(execution.ProcessName, processName), "process %s", execution.ProcessName)
		requireWithinRun(t, "execution executedAt", started, execution.ExecutedAt)
	})
}

func mergeLabels(labels ...map[string]string) map[string]string {
	merged := map[string]string{}
	for _, l := range labels {
		maps.Copy(merged, l)
	}
	return merged
}

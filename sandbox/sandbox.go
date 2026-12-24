package sandbox

import (
	"fmt"
	"strings"

	"github.com/basetenlabs/baseten-go/client/sandboxapi"
)

// Sandbox works in one sandbox: running processes, reading and writing its
// filesystem, and managing its previews, snapshots, and schedules.
//
// Get one from [Client.Create] or [Client.Get], or, without a call, from
// [Client.SandboxFromURL] when the sandbox's URL is already known. A Sandbox
// uses its client's credentials, HTTP client, headers, and retries.
type Sandbox struct {
	client    *Client
	name      string
	url       string
	api       *sandboxapi.Client
	retries   RetryOptions
	process   *ProcessService
	fs        *FileSystemService
	previews  *PreviewService
	drives    *DriveService
	snapshots *SandboxSnapshotService
	schedules *ScheduleService
}

func (c *Client) newSandbox(name, url string) *Sandbox {
	url = strings.TrimRight(url, "/")
	sandbox := &Sandbox{
		client: c,
		name:   name,
		url:    url,
		api: &sandboxapi.Client{
			BaseURL:    url,
			HTTPClient: &authenticatedClient{inner: c.httpClient, tokens: c.tokens},
			Headers:    c.headers,
		},
		retries: c.retries,
	}
	sandbox.process = newProcessService(sandbox)
	sandbox.fs = newFileSystemService(sandbox)
	sandbox.previews = newPreviewService(sandbox)
	sandbox.drives = newDriveService(sandbox)
	sandbox.snapshots = &SandboxSnapshotService{sandbox: sandbox}
	sandbox.schedules = &ScheduleService{sandbox: sandbox}
	return sandbox
}

// Name is the sandbox's name, empty for a Sandbox from
// [Client.SandboxFromURL].
func (s *Sandbox) Name() string {
	return s.name
}

// URL is the base URL of the sandbox's execution API.
func (s *Sandbox) URL() string {
	return s.url
}

// Process runs and inspects processes in the sandbox.
func (s *Sandbox) Process() *ProcessService {
	return s.process
}

// FS reads and writes files and directories in the sandbox.
func (s *Sandbox) FS() *FileSystemService {
	return s.fs
}

// Previews manages the sandbox's previews, which expose its ports on HTTPS
// URLs. Every call fails on a Sandbox from [Client.SandboxFromURL], which has
// no name.
func (s *Sandbox) Previews() *PreviewService {
	return s.previews
}

// Snapshots takes and restores snapshots of the sandbox's memory and
// filesystem. Every call fails on a Sandbox from [Client.SandboxFromURL],
// which has no name.
func (s *Sandbox) Snapshots() *SandboxSnapshotService {
	return s.snapshots
}

// Schedules manages the commands the platform runs in the sandbox on a
// schedule. Every call fails on a Sandbox from [Client.SandboxFromURL], which
// has no name.
func (s *Sandbox) Schedules() *ScheduleService {
	return s.schedules
}

// Drives mounts drives in the sandbox.
func (s *Sandbox) Drives() *DriveService {
	return s.drives
}

// API returns the underlying generated execution API client for this
// sandbox, for operations this package does not wrap. The generated API
// surface is not covered by Go compatibility guarantees and may change between
// versions. The caller must close the body of a response returned by a Raw
// method.
func (s *Sandbox) API() *sandboxapi.Client {
	return s.api
}

// checkName fails for a Sandbox without a name, one from SandboxFromURL. what
// names the resource that needs it in the error.
func (s *Sandbox) checkName(what string) error {
	if s.name == "" {
		return fmt.Errorf("%s need the sandbox's name, which a Sandbox from SandboxFromURL does not have; use Client.Get", what)
	}
	return nil
}

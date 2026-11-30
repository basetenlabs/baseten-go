package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/basetenlabs/baseten-go/internal/volume"
	"github.com/basetenlabs/baseten-go/internal/volume/bdn"
	"github.com/basetenlabs/baseten-go/internal/volume/transfer"
	"hash"
	"io"
)

// PushVolume uploads a directory and publishes it as a new version of a
// volume. [PushVolumeOptions] configures it.
//
// A volume is a versioned directory tree stored by content, so pushing a
// tree that mostly matches one already stored transfers only what differs,
// and downloading the same version twice transfers nothing the second time.
//
// Nothing is visible until the whole tree has been uploaded, so an interrupted
// push publishes nothing. What it uploaded is not wasted: the next push finds
// those objects already stored and skips them.
//
// Each call gets its own token from the client's [VolumeTokenProvider], which
// by default exchanges a new one, and shares nothing else with any other, so
// this is not currently optimized for many calls against the same volume.
func (c *ManagementClient) PushVolume(ctx context.Context, opts PushVolumeOptions) (*PushVolumeResult, error) {
	if err := opts.Ref.validate(); err != nil {
		return nil, err
	}
	// Checked here rather than in the engine's Validate, because the engine is
	// handed a namespace and a volume and never sees the rest of a ref.
	switch {
	case opts.Ref.Path != "":
		return nil, fmt.Errorf("push ref %s names a path; a push publishes a whole tree", opts.Ref)
	case opts.Ref.Tag != "":
		return nil, fmt.Errorf("push ref %s names a tag; apply tags with Tags instead", opts.Ref)
	case opts.Ref.Digest != "":
		return nil, fmt.Errorf("push ref %s names a version; a push creates one", opts.Ref)
	}

	push := volumePushOptions(opts)
	if err := push.Validate(); err != nil {
		return nil, err
	}
	// The exchange reads the namespace from the translated options rather
	// than folding the caller's value a second time: one fold, in the
	// translation, so the namespace the capability token is scoped to and
	// the one the transfer addresses cannot drift apart.
	client, _, err := c.volumeClient(VolumeTokenOptions{
		Client:        c,
		Namespace:     push.Namespace,
		Volume:        push.Volume,
		Hosting:       opts.Hosting,
		Scopes:        volumePushScopes(opts),
		CorrelationID: newVolumeCorrelationID(),
	})
	if err != nil {
		return nil, err
	}

	result, err := transfer.Push(ctx, client, push)
	if err != nil {
		return nil, volumeOpError(err)
	}
	return &PushVolumeResult{
		VersionRef:       pinnedVolumeRef(push.Namespace, push.Volume, result.ManifestDigest),
		Sequence:         result.Sequence,
		HeadUpdated:      result.HeadUpdated,
		HeadMoveDenied:   result.HeadMoveDenied,
		TagsApplied:      result.TagsApplied,
		Files:            result.Files,
		Bytes:            result.Bytes,
		TransferredBytes: result.TransferredBytes,
		Chunks:           result.Chunks,
		Unique:           result.Unique,
		Reused:           result.Reused,
		Existing:         result.Existing,
	}, nil
}

// volumeOpError dresses a volume-service error in the public error type,
// carrying the stable reason and the service's message and wrapping the
// whole original chain, so sentinel matches through errors.Is keep working.
// An error that is not the service's own — a local filesystem failure, a
// cancelled context — comes back as itself.
func volumeOpError(err error) error {
	var se *volume.Error
	if errors.As(err, &se) {
		return &VolumeError{Reason: VolumeErrorReason(se.Reason), Message: se.Message, Err: err}
	}
	return err
}

// volumePushOptions translates the public options into the engine's, exhaustively
// and field by field — the form the parity tests require, because a
// struct-copy shortcut is exactly how a twin drifts silently.
func volumePushOptions(o PushVolumeOptions) transfer.PushOptions {
	opts := transfer.PushOptions{
		// Namespace and Volume fold to lowercase here, with the other
		// conversions, and before the token is scoped to them: the capability
		// the exchange returns must name the volume the transfer will
		// actually address.
		Namespace:       strings.ToLower(o.Ref.Namespace),
		Volume:          strings.ToLower(o.Ref.Volume),
		SourceDir:       o.SourceDir,
		SourceURI:       o.SourceURI,
		Tags:            o.Tags,
		RequireHeadMove: o.RequireHeadMove,
		NewHasher:       o.Hasher,
		// The concurrency literal is keyed and exhaustive for the same reason
		// the translation is: the parity tests hold the twins together, and a
		// field dropped here is a silently ignored option.
		Concurrency: volume.Concurrency{
			FileJobs:         o.Concurrency.FileJobs,
			ChunkOperations:  o.Concurrency.ChunkOperations,
			MaxBytesInFlight: o.Concurrency.MaxBytesInFlight,
		},
		Progress: volumeProgressAdapter(o.Progress),
	}
	if o.Store != nil {
		opts.DownloadObject = volumeStoreDownloader(o.Store)
		opts.Decompress = o.Store.Decompressor
	}
	return opts
}

func volumeProgressAdapter(fn func(VolumeProgress)) volume.ProgressFunc {
	if fn == nil {
		return nil
	}
	return func(p volume.Progress) {
		fn(VolumeProgress{
			Phase:            VolumePhase(p.Phase),
			Files:            p.Files,
			TotalFiles:       p.TotalFiles,
			Bytes:            p.Bytes,
			TotalBytes:       p.TotalBytes,
			TransferredBytes: p.TransferredBytes,
		})
	}
}

// volumeEntryHandlerAdapter adapts the public handler to the engine's.
func volumeEntryHandlerAdapter(
	fn func(context.Context, VolumePulledEntry) error,
) func(context.Context, volume.Entry, io.Reader) error {
	if fn == nil {
		return nil
	}
	return func(ctx context.Context, entry volume.Entry, r io.Reader) error {
		return fn(ctx, VolumePulledEntry{VolumeEntry: publicVolumeEntry(entry), Reader: r})
	}
}

// publicVolumeEntry gives an entry its public shape: the path gains its
// leading slash, the kind becomes a named string rather than an integer, and
// the wire widths widen to the ones a caller expects.
func publicVolumeEntry(entry volume.Entry) VolumeEntry {
	return VolumeEntry{
		// Slash-prefixed publicly, bare on the wire: the leading slash is what
		// makes an entry's path assignable straight to VolumeRef.Path, and
		// equal to what parsing that ref yields.
		Path:       "/" + entry.Path,
		Kind:       volumeEntryKind(entry.Kind),
		Size:       int64(entry.Size),
		Mode:       uint32(entry.Mode),
		ModTime:    entry.MTime,
		LinkTarget: entry.Target,
	}
}

// volumeEntryKind names an entry kind. An unrecognized one would mean the
// engine grew a kind this translation does not know, so it is reported as
// itself rather than silently becoming a file.
func volumeEntryKind(kind volume.EntryKind) VolumeEntryKind {
	switch kind {
	case volume.EntryKindFile:
		return VolumeEntryKindFile
	case volume.EntryKindDirectory:
		return VolumeEntryKindDirectory
	case volume.EntryKindSymlink:
		return VolumeEntryKindSymlink
	}
	return VolumeEntryKind(fmt.Sprintf("unknown(%d)", uint8(kind)))
}

// volumeStoreDownloader adapts the public store to the engine's downloader seam.
func volumeStoreDownloader(store VolumeObjectStore) volume.ObjectDownloader {
	return func(ctx context.Context, req volume.ObjectDownload) (*volume.ObjectResult, error) {
		res, err := store.DownloadObject(ctx, VolumeObjectDownload{
			Endpoint: req.Endpoint,
			Region:   req.Region,
			Bucket:   req.Bucket,
			Key:      req.Key,
			Credentials: VolumeObjectCredentials{
				AccessKeyID:     req.Credentials.AccessKeyID,
				SecretAccessKey: req.Credentials.SecretAccessKey,
				SessionToken:    req.Credentials.SessionToken,
			},
			ExpectedSize: req.ExpectedSize,
		})
		if err != nil || res == nil {
			return nil, err
		}
		return &volume.ObjectResult{Body: res.Body, ContentType: res.ContentType, Size: res.Size}, nil
	}
}

// PullVolume downloads a version of a volume into a directory.
// [PullVolumeOptions] configures it.
//
// A volume is a versioned directory tree stored by content, so pushing a
// tree that mostly matches one already stored transfers only what differs,
// and downloading the same version twice transfers nothing the second time.
//
// Every chunk is checked against its recorded digest before it is written, so
// a corrupted or truncated read fails the download rather than producing a
// file that merely looks complete. An interrupted download can be run again
// and picks up where it stopped.
//
// Each call gets its own token from the client's [VolumeTokenProvider], which
// by default exchanges a new one, and resolves the ref again, sharing nothing
// else with any other call, so this is not currently optimized for many calls
// against the same volume.
func (c *ManagementClient) PullVolume(ctx context.Context, opts PullVolumeOptions) (*PullVolumeResult, error) {
	if err := opts.Ref.validate(); err != nil {
		return nil, err
	}
	// Checked here rather than in the engine's Validate, which is handed the
	// prefix this resolves to and cannot tell an absent one from a refused one.
	if opts.StripRefPath && (opts.Ref.Path == "" || opts.Ref.Path == "/") {
		return nil, fmt.Errorf(
			"pull ref %s names no path for StripRefPath to strip", opts.Ref)
	}

	pull := volumePullOptions(opts)
	if err := pull.Validate(); err != nil {
		return nil, err
	}

	client, _, err := c.volumeClient(VolumeTokenOptions{
		Client:        c,
		Namespace:     pull.Ref.Namespace,
		Volume:        pull.Ref.Volume,
		Hosting:       opts.Hosting,
		Scopes:        []VolumeTokenScope{VolumeTokenScopePull},
		CorrelationID: newVolumeCorrelationID(),
	})
	if err != nil {
		return nil, err
	}

	result, err := transfer.Pull(ctx, client, pull)
	if err != nil {
		return nil, volumeOpError(err)
	}
	warnings := make([]VolumeWarning, 0, len(result.Warnings))
	for _, w := range result.Warnings {
		warnings = append(warnings, VolumeWarning{Path: w.Path, Kind: VolumeWarningKind(w.Kind), Detail: w.Detail})
	}
	return &PullVolumeResult{
		VersionRef:       pinnedVolumeRef(pull.Ref.Namespace, pull.Ref.Volume, result.ManifestDigest),
		Files:            result.Files,
		Bytes:            result.Bytes,
		TransferredBytes: result.TransferredBytes,
		SelectedFiles:    result.SelectedFiles,
		TotalFiles:       result.TotalFiles,
		ChunksFetched:    result.ChunksFetched,
		ChunksReused:     result.ChunksReused,
		Warnings:         warnings,
	}, nil
}

// volumePullOptions translates the public options into the engine's, exhaustively
// and field by field, like volumePushOptions.
//
// A path on the ref is lowered to an Include of that path and nothing more, so
// naming one narrows the download exactly as adding it to Include would. Both
// are volume-root-relative, and setting both selects the union rather than
// intersecting them.
//
// The namespace and volume fold to lowercase here, as they do for a push, so
// the volume the capability token is scoped to cannot differ from the one the
// transfer addresses.
func volumePullOptions(o PullVolumeOptions) transfer.PullOptions {
	// The root path narrows nothing, and an Include of "" would not mean the
	// whole volume to the engine.
	include := o.Include
	refPath := ""
	if o.Ref.Path != "" && o.Ref.Path != "/" {
		refPath = strings.TrimPrefix(o.Ref.Path, "/")
		include = append(append(make([]string, 0, len(o.Include)+1), o.Include...), refPath)
	}
	// The engine takes the prefix as a path rather than a flag, since that is
	// what naming a destination entry needs. Publicly it is a flag, because
	// the only prefix worth standing for is the one the ref already named and
	// a second spelling of it could disagree with the first.
	stripPrefix := ""
	if o.StripRefPath {
		stripPrefix = refPath
	}

	opts := transfer.PullOptions{
		Ref: bdn.ResolveRequest{
			Namespace: strings.ToLower(o.Ref.Namespace),
			Volume:    strings.ToLower(o.Ref.Volume),
			Tag:       o.Ref.Tag,
			Digest:    o.Ref.Digest,
		},
		DestDir:      o.DestDir,
		EntryHandler: volumeEntryHandlerAdapter(o.EntryHandler),
		Overwrite:    o.Overwrite,
		Include:      include,
		Restart:      o.Restart,
		StripPrefix:  stripPrefix,
		NewHasher:    o.Hasher,
		// Keyed and exhaustive like volumePushOptions's, and for the same
		// reason.
		Concurrency: volume.Concurrency{
			FileJobs:         o.Concurrency.FileJobs,
			ChunkOperations:  o.Concurrency.ChunkOperations,
			MaxBytesInFlight: o.Concurrency.MaxBytesInFlight,
		},
		Progress: volumeProgressAdapter(o.Progress),
	}
	if o.Store != nil {
		opts.DownloadObject = volumeStoreDownloader(o.Store)
		opts.Decompress = o.Store.Decompressor
	}
	return opts
}

// FetchVolumeManifest reads the list of entries in a version of a volume.
// [FetchVolumeManifestOptions] configures it.
//
// This is the metadata read behind listing a volume's contents and describing
// one entry: what the version holds, at what size and mode, and nothing about
// the bytes. Reading the bytes is [ManagementClient.PullVolume], whose
// EntryHandler streams them without writing a directory.
//
// The document is verified against the digest the version resolved to before
// any of it is reported, and it is read in one pass rather than held whole, so
// [FetchVolumeManifestOptions.EntryFilter] narrowing to one subtree of a large
// volume holds only that subtree.
//
// Each call gets its own token from the client's [VolumeTokenProvider], which
// by default exchanges a new one, and resolves the ref again, sharing nothing
// else with any other call, so this is not currently optimized for many calls
// against the same volume.
func (c *ManagementClient) FetchVolumeManifest(
	ctx context.Context, opts FetchVolumeManifestOptions,
) (*VolumeManifest, error) {
	if err := opts.Ref.validate(); err != nil {
		return nil, err
	}
	fetch := volumeManifestOptions(opts)
	if err := fetch.Validate(); err != nil {
		return nil, err
	}

	client, _, err := c.volumeClient(VolumeTokenOptions{
		Client:        c,
		Namespace:     fetch.Ref.Namespace,
		Volume:        fetch.Ref.Volume,
		Hosting:       opts.Hosting,
		Scopes:        []VolumeTokenScope{VolumeTokenScopePull},
		CorrelationID: newVolumeCorrelationID(),
	})
	if err != nil {
		return nil, err
	}

	result, err := transfer.FetchManifest(ctx, client, fetch)
	if err != nil {
		return nil, volumeOpError(err)
	}

	entries := result.Manifest.Entries()
	manifest := &VolumeManifest{
		VersionRef: pinnedVolumeRef(fetch.Ref.Namespace, fetch.Ref.Volume, result.ManifestDigest),
		EntryCount: int64(result.EntryCount),
		TotalSize:  int64(result.TotalSize),
		Entries:    make([]VolumeEntry, 0, len(entries)),
	}
	for _, entry := range entries {
		manifest.Entries = append(manifest.Entries, publicVolumeEntry(entry))
	}
	return manifest, nil
}

// pinnedVolumeRef names the version an operation settled on: the volume it
// addressed, pinned to the digest it resolved to, and carrying no path, so an
// entry's path can be assigned straight onto it to name that entry.
//
// The namespace and volume come from the translated options rather than the
// caller's ref, so what is reported is what was actually addressed, folded
// exactly as the capability token was scoped.
func pinnedVolumeRef(namespace, vol string, digest volume.Digest) VolumeRef {
	return VolumeRef{Namespace: namespace, Volume: vol, Digest: digest.String()}
}

// volumeManifestOptions translates the public options into the engine's,
// exhaustively and field by field, like volumePullOptions.
//
// A path on the ref becomes part of the filter rather than a separate
// narrowing, since both are decisions about which entries to keep and one
// predicate is what the decoder takes.
func volumeManifestOptions(o FetchVolumeManifestOptions) transfer.ManifestOptions {
	opts := transfer.ManifestOptions{
		Ref: bdn.ResolveRequest{
			Namespace: strings.ToLower(o.Ref.Namespace),
			Volume:    strings.ToLower(o.Ref.Volume),
			Tag:       o.Ref.Tag,
			Digest:    o.Ref.Digest,
		},
		EntryFilter: volumeEntryFilter(strings.TrimPrefix(o.Ref.Path, "/"), o.EntryFilter),
		NewHasher:   o.Hasher,
	}
	if o.Store != nil {
		opts.DownloadObject = volumeStoreDownloader(o.Store)
		opts.Decompress = o.Store.Decompressor
	}
	return opts
}

// volumeEntryFilter combines the ref's path with the caller's filter: an
// entry is kept when it is at or under the path and the filter also keeps it.
// Both narrow, so they compose by conjunction, unlike a pull's Include
// entries, which each select and therefore union.
//
// The path matches on slash boundaries, so a path of "config" does not also
// take "configuration.json", and matching nothing yields no entries rather
// than an error: a read reporting that a path holds nothing is an answer,
// where a download that produced nothing failed to do what was asked.
func volumeEntryFilter(
	prefix string, fn func(context.Context, VolumeEntry) bool,
) func(context.Context, volume.Entry) bool {
	if prefix == "" && fn == nil {
		return nil
	}
	return func(ctx context.Context, entry volume.Entry) bool {
		if prefix != "" && entry.Path != prefix && !strings.HasPrefix(entry.Path, prefix+"/") {
			return false
		}
		if fn == nil {
			return true
		}
		return fn(ctx, publicVolumeEntry(entry))
	}
}

// volumeClient builds a protocol client whose credentials come from exchanging
// the API key for a capability token over a namespace and a volume.
//
// The token is narrowed to the one volume the transfer addresses and carries
// only the scopes asked for, so credentials are not reusable across volumes.
func (c *ManagementClient) volumeClient(opts VolumeTokenOptions) (*bdn.Client, *volumeTokenSource, error) {
	// Checked before any request, so an unknown hosting fails the operation
	// rather than reaching the exchange or a caller's provider.
	if _, err := opts.Hosting.apiHosting(); err != nil {
		return nil, nil, err
	}
	// One HTTP client, the management client's own: the per-operation
	// override is gone — a program that needs a different transport
	// configures it once, where every other call already gets it.
	httpClient := c.api.HTTPClient
	tokens := c.volumeTokenSource(opts)
	client, err := bdn.New(bdn.Options{
		HTTPClient: httpClient,
		Tokens:     tokens.tokenSource(),
	})
	if err != nil {
		return nil, nil, err
	}
	return client, tokens, nil
}

// volumePushScopes is what a push asks for, and asks for nothing beyond it.
//
// The exchange refuses rather than narrows: a scope the caller has no
// permission for fails the whole exchange with no token at all. So an
// unnecessary scope does not cost a smaller grant, it costs the transfer.
//
// PULL earns its place only when the caller supplied both seams that read the
// previous version, and that condition has to stay exactly that: request PUSH
// without PULL and the prior-version lookup is refused, which the push treats
// as "no previous version" and carries on uploading everything — no error,
// nothing in the result to notice.
//
// TAG is asked for only when tags are actually being applied, since applying
// one at commit is gated like setting a tag directly. Moving head needs no
// scope of its own beyond push.
func volumePushScopes(opts PushVolumeOptions) []VolumeTokenScope {
	scopes := []VolumeTokenScope{VolumeTokenScopePush}
	if len(opts.Tags) > 0 {
		scopes = append(scopes, VolumeTokenScopeTag)
	}
	if opts.Store != nil {
		scopes = append(scopes, VolumeTokenScopePull)
	}
	return scopes
}

// ErrMalformedVolumeEndpoint reports a token-exchange response whose volume
// endpoint is present but unusable — an empty string where a URL belongs. It
// is a service-side defect, deliberately distinct from [ErrNoVolumeAPI]'s
// null, which is the deployment saying it has no volume API at all. It stays
// a sentinel here rather than becoming a reason on the volume error type:
// reasons report the volume service refusing an operation, and this response
// comes from the management API's exchange before that service is ever
// reached — a reason would report a refusal from a service that never spoke.
var ErrMalformedVolumeEndpoint = errors.New("the token exchange returned an empty volume endpoint")

// ErrNoVolumeAPI reports that the environment has no volume service to talk
// to. It is a deployment fact rather than a failure, and distinct from a
// transport error, so a caller can say so plainly instead of surfacing
// something that reads like an outage.
var ErrNoVolumeAPI = errors.New("this environment does not expose a volume API")

// tokenRefreshMargin is how long before a token expires the client exchanges a
// new one. Tokens cannot be renewed, so this is the difference between a
// transfer that carries on and one that has every request in flight rejected
// at once and has to recover.
const tokenRefreshMargin = 2 * time.Minute

// tokenExchangeTimeout bounds one call to the token provider. The call runs
// while the token source's mutex is held — every other operation on the
// transfer queues behind it — so a hung network call must not be allowed to
// hold the lock until the caller's own deadline, which a long push may not
// have set at all. Ten seconds is generous for one small HTTPS POST and still
// frees the mutex promptly when the management API is unreachable.
const tokenExchangeTimeout = 10 * time.Second

// VolumeTokenScope is a capability a volume token can carry.
//
// Unstable: volume token exchange may be replaced by the volume API accepting
// Baseten access tokens directly, so this may change or be removed in any
// version.
type VolumeTokenScope string

// Unstable: volume token exchange may be replaced by the volume API accepting
// Baseten access tokens directly, so these may change or be removed in any
// version.
const (
	// VolumeTokenScopePull reads volumes.
	VolumeTokenScopePull VolumeTokenScope = "PULL"
	// VolumeTokenScopePush publishes new versions of volumes.
	VolumeTokenScopePush VolumeTokenScope = "PUSH"
	// VolumeTokenScopeTag sets tags on volume versions.
	VolumeTokenScopeTag VolumeTokenScope = "TAG"
)

// VolumeTokenProvider supplies the tokens volume pushes, pulls, and manifest
// fetches send to the volume API. Set it with
// [ManagementClientOptions.VolumeTokenProvider].
//
// Each operation asks for a token once and reuses it for the whole operation.
// It asks again only when the token is within two minutes of expiring, or with
// [VolumeTokenOptions.RefusedToken] set when the volume API refused it.
//
// A provider that caches tokens may return any token minted with the same
// credentials against the same Baseten environment as
// [VolumeTokenOptions.Client], for the same namespace, volume, and hosting,
// that carries at least the requested scopes. A token minted with other
// credentials can belong to another organization, whose volume of the same
// name the operation would then address. On a miss a caching provider can
// pass the options to [DefaultVolumeTokenProvider].
//
// Unstable: volume token exchange may be replaced by the volume API accepting
// Baseten access tokens directly, so this may change or be removed in any
// version.
type VolumeTokenProvider interface {
	VolumeToken(ctx context.Context, opts VolumeTokenOptions) (VolumeToken, error)
}

// VolumeTokenOptions is what a [VolumeTokenProvider] is told about the token it
// is asked for.
//
// Unstable: volume token exchange may be replaced by the volume API accepting
// Baseten access tokens directly, so this may change or be removed in any
// version.
type VolumeTokenOptions struct {
	// Client is the management client running the operation.
	// [DefaultVolumeTokenProvider] exchanges its credentials for the token.
	Client *ManagementClient

	// Namespace is the namespace the token must cover, in lowercase.
	Namespace string

	// Volume is the volume the token must cover, in lowercase.
	Volume string

	// Hosting is the hosting the operation was given. Empty lets the service
	// pick your organization's only hosting.
	Hosting VolumeHosting

	// Scopes are the capabilities the operation needs. A token carrying more
	// also works.
	Scopes []VolumeTokenScope

	// RefusedToken is a token the volume API refused before its stated
	// expiry. Providers that cache tokens must not return it again.
	RefusedToken string

	// CorrelationID identifies the operation in Baseten's logs. A provider
	// that exchanges a new token sends it with the exchange.
	CorrelationID string
}

// VolumeToken is a token for the volume API.
//
// Unstable: volume token exchange may be replaced by the volume API accepting
// Baseten access tokens directly, so this may change or be removed in any
// version.
type VolumeToken struct {
	// Token is sent as "Authorization: Bearer <Token>" to the volume API.
	Token string

	// Endpoint is the base URL of the volume API the token is for.
	Endpoint string

	// ExpiresAt is when the token stops working. Zero means no stated expiry.
	ExpiresAt time.Time
}

// DefaultVolumeTokenProvider returns the provider volume operations use when
// [ManagementClientOptions.VolumeTokenProvider] is nil. It exchanges the
// credentials of [VolumeTokenOptions.Client] for a new token on every call and
// caches nothing. It ignores the client's configured provider, so a caching
// provider can call it on a miss.
//
// Unstable: volume token exchange may be replaced by the volume API accepting
// Baseten access tokens directly, so this may change or be removed in any
// version.
func DefaultVolumeTokenProvider() VolumeTokenProvider {
	return defaultVolumeTokenProvider{}
}

type defaultVolumeTokenProvider struct{}

func (defaultVolumeTokenProvider) VolumeToken(
	ctx context.Context, opts VolumeTokenOptions,
) (VolumeToken, error) {
	if opts.Client == nil {
		return VolumeToken{}, errors.New("exchange volume token: no management client")
	}
	return opts.Client.exchangeVolumeToken(ctx, opts)
}

// volumeTokenSource gets a capability token from the client's token provider
// and holds on to it for one operation, until it nears expiry or something
// rejects it.
//
// Tokens are short-lived and cannot be renewed, so a transfer long enough to
// outlive one has to exchange again rather than fail. There are two ways that
// happens. The expiry the service reports lets the token be replaced before
// anything breaks, which is the quiet path. The service rejecting a token is
// the fallback, for a clock that disagrees or a credential revoked early.
//
// The fallback has to handle an expiry rejecting every request in flight at
// once, so the caller names the token it was refused rather than merely asking
// for a refresh. A rejection naming a token that has already been replaced is
// answered with the replacement, which turns a transfer's worth of
// simultaneous rejections into one exchange instead of one per request. That
// collapse is not only an efficiency: the exchange endpoint is rate limited
// per API key, and a transfer's worth of simultaneous exchanges would spend
// that budget on a single expiry.
func (c *ManagementClient) volumeTokenSource(opts VolumeTokenOptions) *volumeTokenSource {
	provider := c.volumeTokenProvider
	if provider == nil {
		provider = DefaultVolumeTokenProvider()
	}
	return &volumeTokenSource{
		provider:  provider,
		opts:      opts,
		proactive: true,
	}
}

type volumeTokenSource struct {
	provider VolumeTokenProvider
	// opts is what every request to the provider carries, apart from the
	// refused token.
	opts VolumeTokenOptions

	mu      sync.Mutex
	current *VolumeToken

	// proactive goes false once a replacement arrives already inside the
	// refresh margin. A freshly minted token that is already near expiry is
	// pathological — it means the server's TTL fits inside our refresh
	// margin — and the latch chooses degraded once-per-refusal refresh over
	// hammering the exchange's rate limit for nothing. A deployment issuing tokens shorter than the margin — or
	// a clock far enough ahead — would otherwise make every attempt of every
	// request exchange a token that is instantly stale again, serialized
	// behind this mutex, until the endpoint's per-key rate limit ends the
	// transfer and starves everything else using that key.
	//
	// Giving up on the quiet path leaves the rejection path, which exchanges
	// once per refusal rather than once per attempt. That is the right
	// degraded mode: slower and noisier, but bounded.
	proactive bool
}

// get returns a usable token, exchanging one when there is none, when the one
// held is near expiry, or when the caller reports that the one it used was
// refused.
func (s *volumeTokenSource) get(ctx context.Context, rejected string) (*VolumeToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Whether this exchange is a replacement for a token still in hand, as
	// opposed to acquiring the first one. Only a replacement can show that
	// refreshing is not helping: a first token that happens to arrive near
	// expiry says nothing about what a fresh one would look like.
	replacing := s.current != nil && s.proactive && volumeTokenNearExpiry(*s.current)

	if s.current != nil && s.current.Token != rejected && !replacing {
		return s.current, nil
	}
	// Bounded because the mutex is held across this call; see
	// tokenExchangeTimeout.
	exchangeCtx, cancel := context.WithTimeout(ctx, tokenExchangeTimeout)
	defer cancel()
	opts := s.opts
	opts.RefusedToken = rejected
	token, err := s.provider.VolumeToken(exchangeCtx, opts)
	if err != nil {
		return nil, err
	}
	if token.Token == "" || token.Endpoint == "" {
		return nil, errors.New("volume token provider returned a token without a value or endpoint")
	}
	s.current = &token

	// A replacement already inside the margin bought nothing, and asking again
	// on the next attempt would mean an exchange per attempt for the rest of
	// the transfer.
	if replacing && volumeTokenNearExpiry(token) {
		s.proactive = false
	}
	return s.current, nil
}

// volumeTokenNearExpiry reports whether the token is close enough to expiring
// that a transfer should not start another request with it. A token with no
// stated expiry never is.
func volumeTokenNearExpiry(t VolumeToken) bool {
	return !t.ExpiresAt.IsZero() && time.Until(t.ExpiresAt) < tokenRefreshMargin
}

// tokenSource adapts the source to what the protocol client asks for.
func (s *volumeTokenSource) tokenSource() bdn.TokenSource {
	return func(ctx context.Context, rejected string) (string, string, error) {
		token, err := s.get(ctx, rejected)
		if err != nil {
			return "", "", err
		}
		return token.Token, token.Endpoint, nil
	}
}

// granted returns the token currently held, for a caller that needs to know
// what the service actually authorized. Nil before the first exchange.
func (s *volumeTokenSource) granted() *VolumeToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// exchangeVolumeToken trades the API key for a capability token over a
// namespace, narrowed to a single volume, which the endpoint requires. The
// call goes through the generated management API client, so
// the base URL, transport, authentication, and user agent behave the same as
// every other management call.
func (c *ManagementClient) exchangeVolumeToken(
	ctx context.Context,
	opts VolumeTokenOptions,
) (VolumeToken, error) {
	hosting, err := opts.Hosting.apiHosting()
	if err != nil {
		return VolumeToken{}, err
	}
	req := managementapi.CreateVolumeTokenRequest{
		Scopes:     make([]managementapi.VolumeTokenScope, 0, len(opts.Scopes)),
		Namespaces: []string{opts.Namespace},
		Volumes:    []string{opts.Volume},
	}
	for _, scope := range opts.Scopes {
		req.Scopes = append(req.Scopes, managementapi.VolumeTokenScope(scope))
	}
	if hosting != "" {
		req.Hosting = &hosting
	}
	if opts.CorrelationID != "" {
		req.CorrelationId = &opts.CorrelationID
	}

	decoded, err := c.api.PostVolumesToken(ctx, req)
	if err != nil {
		return VolumeToken{}, fmt.Errorf("exchange volume token: %w", err)
	}
	if decoded.Token == "" {
		return VolumeToken{}, errors.New("exchange volume token: the response carried no token")
	}
	if decoded.BdnEndpoint == nil {
		// Distinguished from a malformed response on purpose: null means the
		// deployment is not serving volumes yet, which the caller can do
		// nothing about and should not see as a transport failure later.
		return VolumeToken{}, fmt.Errorf("exchange volume token: %w", ErrNoVolumeAPI)
	}
	if *decoded.BdnEndpoint == "" {
		// An empty string is not the deployment saying "no volumes" — null
		// says that — it is a response this client cannot use, and calling it
		// a missing capability would send an operator hunting deployment
		// configuration for what is actually a service bug.
		return VolumeToken{}, fmt.Errorf("exchange volume token: %w", ErrMalformedVolumeEndpoint)
	}
	return VolumeToken{
		Token:     decoded.Token,
		Endpoint:  *decoded.BdnEndpoint,
		ExpiresAt: decoded.ExpiresAt,
	}, nil
}

// newVolumeCorrelationID mints an identifier for one transfer, which the service
// echoes into its own logs and carries onward as a header. It makes a report
// of "my push failed" answerable from the other side without guessing which
// push.
//
// One per transfer rather than per exchange, so a refresh or a retry mid-push
// correlates with the push it belongs to. The characters are constrained to
// printable ASCII with no spaces, which is what the field accepts; an empty or
// space-bearing value would be rejected, and rejection there fails the whole
// exchange rather than dropping the field.
func newVolumeCorrelationID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// The identifier only correlates logs; a transfer should not fail
		// because one could not be minted.
		return "baseten-go"
	}
	return "baseten-go-" + hex.EncodeToString(b[:])
}

// The volume vocabulary — options, results, progress, warnings, the
// concurrency knobs, and the seam a caller fills in — is defined in this file,
// fully and without aliases; the error type lives in volume_errors.go and the
// operations are methods on ManagementClient in management_volume.go. The
// translation between these types and the internal engines is deliberately
// exhaustive and field-by-field, and the parity tests hold the two sides
// together: a field added on either side without its twin is a red test.
// The engines' mechanics — the limiter, its permit, its outcome — are never
// public; their semantics changed twice in one review cycle, and neither
// change would have been API-compatible had they been exported.

// VolumeConcurrencyOptions is a transfer's concurrency limits. The zero value
// means defaults: concurrent files follow the pinned object-operation count
// when one is set and otherwise default to 256, in-flight object operations
// adapt to what the origin will bear, and two gibibytes of chunk data may be
// resident in memory.
//
// A wide fan-out is served best by an injected HTTPClient whose transport
// raises MaxIdleConnsPerHost toward the operation ceiling: the default
// transport parks only two idle connections per host, so most requests in a
// wide wave open a fresh connection instead of reusing one.
type VolumeConcurrencyOptions struct {
	// FileJobs is how many files are processed concurrently on push. Zero
	// means the default.
	FileJobs int

	// ChunkOperations pins how many object operations may be in flight. Zero
	// does not mean "some default": it means the limit is not pinned, and a
	// transfer adapts it to what the origin will bear. Setting it caps the
	// load a transfer places on a shared machine or a metered link, and is
	// honoured exactly.
	ChunkOperations int

	// MaxBytesInFlight caps the chunk data resident in memory. Zero means
	// the two-gibibyte default.
	MaxBytesInFlight int64
}

// VolumePhase names the part of a transfer that progress is being reported
// for.
type VolumePhase string

const (
	VolumePhaseScan     VolumePhase = "scan"
	VolumePhaseUpload   VolumePhase = "upload"
	VolumePhaseCommit   VolumePhase = "commit"
	VolumePhaseResolve  VolumePhase = "resolve"
	VolumePhaseDownload VolumePhase = "download"
	VolumePhasePublish  VolumePhase = "publish"
)

// VolumeProgress is a transfer's state at one moment. Counts within a phase
// only ever increase.
type VolumeProgress struct {
	Phase VolumePhase

	Files      int64
	TotalFiles int64

	// Bytes counts logical file bytes processed, including reused chunks,
	// rather than network traffic. Uploads and downloads to disk advance it
	// as chunks complete.
	Bytes      int64
	TotalBytes int64

	// TransferredBytes counts chunk payload bytes observed in this phase.
	// Locally reused chunks, metadata, and protocol overhead are excluded.
	// Uploads count body bytes read by the transport, including retries and
	// partial attempts; these reads do not guarantee delivery to the server.
	// Downloads count body bytes before decompression, including failed reads.
	// Retries hidden inside the caller's downloader are not observable.
	TransferredBytes int64
}

// VolumeObjectCredentials are the short-lived read-only credentials the
// volume service leases for reading a namespace's objects.
type VolumeObjectCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// VolumeObjectDownload names one object to read from the store.
type VolumeObjectDownload struct {
	// Endpoint is empty for AWS itself and a base URL otherwise. The two
	// address buckets differently, which is why the distinction is passed
	// through rather than resolved here.
	Endpoint string
	Region   string
	Bucket   string
	Key      string

	Credentials VolumeObjectCredentials

	// ExpectedSize is the object's size when it is known, and zero when it
	// is not. A chunk's length comes from the manifest, so it is known; a
	// manifest's own size is not.
	ExpectedSize int64
}

// VolumeObjectResult is an open object.
type VolumeObjectResult struct {
	Body io.ReadCloser

	// ContentType is the stored media type, and is the only thing that says
	// how the bytes are encoded. The service decides at write time whether
	// to compress an object, and the key does not record what it chose, so
	// a reader that guessed from the key would eventually guess wrong.
	ContentType string

	// Size is the stored length, which for a compressed object is the
	// compressed length rather than the object's own.
	Size int64
}

// VolumeObjectStore reads stored objects. The caller supplies it so this
// module needs no cloud SDK or compression library of its own; the two
// methods are one interface because they are only ever usable together — the
// service decides per object whether to compress what it stores, so a reader
// that can download but not decompress will fail on an arbitrary subset of
// objects. aws-sdk-go-v2's GetObject and github.com/klauspost/compress/zstd
// fill the two methods.
//
// DownloadObject owns its own retrying: an error returned from it has
// already exhausted whatever budget the implementation has, and ends the
// operation that asked for the object.
type VolumeObjectStore interface {
	// DownloadObject opens one object for reading.
	DownloadObject(ctx context.Context, req VolumeObjectDownload) (*VolumeObjectResult, error)

	// Decompressor wraps a reader of zstd-compressed bytes in one that
	// yields the original bytes.
	Decompressor(r io.Reader) (io.ReadCloser, error)
}

// VolumeWarningKind names what a download's containment check found, so a
// caller can branch without parsing prose.
type VolumeWarningKind uint8

const (
	// VolumeWarningKindDanglingLink: a symlink's target resolves to a path
	// the volume has nothing at.
	VolumeWarningKindDanglingLink VolumeWarningKind = iota + 1
	// VolumeWarningKindLinkThroughFile: a symlink resolves through an entry
	// recorded as a file, which a real filesystem answers with ENOTDIR.
	VolumeWarningKindLinkThroughFile
	// VolumeWarningKindParentUnrecorded: an entry's ancestors up to the
	// nearest recorded one are all implicit — nothing records the parent
	// directory.
	VolumeWarningKindParentUnrecorded
	// VolumeWarningKindPathNormalized: the entry's path was recorded
	// root-anchored — "/a/b" — and was normalized to a relative one on
	// download. Only volumes published before the containment rule carry
	// that shape; pushing it is refused, so this warning marks a legacy
	// volume, never a fresh push.
	VolumeWarningKindPathNormalized
)

// VolumeWarning is a containment finding that did not stop a download:
// harmless to write out, present in volumes published before the containment
// rule, and worth telling the caller about.
type VolumeWarning struct {
	// Path is the entry the finding is about.
	Path string
	// Kind is the finding, typed.
	Kind VolumeWarningKind
	// Detail says what was found, in prose.
	Detail string
}

// String renders the finding for a human; the typed fields are the API.
func (w VolumeWarning) String() string {
	return w.Path + ": " + w.Detail
}

// VolumeHosting is where a volume is stored. The same name in two hostings is
// two different volumes. Empty lets the service pick your organization's only
// hosting; an organization with more than one must name it.
type VolumeHosting string

const (
	// VolumeHostingBasetenCloud is Baseten's shared fleet.
	VolumeHostingBasetenCloud VolumeHosting = "BASETEN_CLOUD"
	// VolumeHostingSingleTenant is your organization's single-tenant hosting.
	VolumeHostingSingleTenant VolumeHosting = "SINGLE_TENANT"
	// VolumeHostingSelfHosted is hosting in your own cloud account.
	VolumeHostingSelfHosted VolumeHosting = "SELF_HOSTED"
)

// apiHosting translates a hosting into the management API's value, empty for
// empty, which the exchange leaves out.
func (h VolumeHosting) apiHosting() (managementapi.VolumeHosting, error) {
	switch h {
	case "":
		return "", nil
	case VolumeHostingBasetenCloud:
		return managementapi.VolumeHosting_BASETEN_CLOUD, nil
	case VolumeHostingSingleTenant:
		return managementapi.VolumeHosting_SINGLE_TENANT, nil
	case VolumeHostingSelfHosted:
		return managementapi.VolumeHosting_SELF_HOSTED, nil
	}
	return "", fmt.Errorf("unknown volume hosting %q", string(h))
}

// PushVolumeOptions configures [ManagementClient.PushVolume].
type PushVolumeOptions struct {
	// Ref names the volume to publish to. The volume is created if it does not
	// exist; the namespace must already.
	//
	// It must name a volume and nothing more specific. A path is refused
	// because a push publishes a whole tree rather than writing into one, and
	// a tag or digest is refused because a selector picks out an existing
	// version everywhere else, where here it would be setting one: apply tags
	// with Tags instead.
	//
	// Use [ParseVolumeRef] to read one from a string.
	Ref VolumeRef

	// Hosting chooses where the volume is stored. Empty lets the service pick
	// your organization's only hosting; an organization with more than one
	// must set it.
	Hosting VolumeHosting

	// SourceDir is the directory to push. It is walked without following
	// symlinks, which are recorded as links.
	SourceDir string

	// Tags are applied atomically with the publish, so a tag never points at
	// a version that is only partly uploaded. The reserved name "head" is
	// not a tag; see RequireHeadMove.
	Tags []string

	// RequireHeadMove fails the push before it uploads anything if the
	// credential does not carry permission to move the volume's head.
	// Without it, such a push still publishes the version, and refs without
	// a tag keep resolving to the previous one — reported as HeadMoveDenied.
	//
	// See [PushVolumeResult.HeadMoveDenied]: with a credential from this
	// client's own exchange, the condition this guards against is not
	// expected to arise.
	RequireHeadMove bool

	// Hasher returns an unkeyed BLAKE3 hash with a 32-byte digest. Required —
	// the digest is the whole content-addressing scheme, so getting it wrong
	// produces a volume no other client can read, and it is supplied here so
	// this module carries no hashing library of its own. Both common
	// libraries produce the right hash when told the size explicitly or by
	// default:
	//
	//	github.com/zeebo/blake3:   func() hash.Hash { return blake3.New() }
	//	lukechampine.com/blake3:   func() hash.Hash { return blake3.New(32, nil) }
	//
	// A 64-byte extended output is the mistake to watch for; the hasher is
	// checked against the published test vectors before a transfer starts.
	Hasher func() hash.Hash

	// Store lets the push read the volume's previous version, so a file
	// whose bytes have not changed is not uploaded again. Optional: without
	// it the push uploads everything, which is slower and produces the same
	// version.
	Store VolumeObjectStore

	// Progress is called as the push proceeds, never concurrently with
	// itself. It should return promptly.
	Progress func(VolumeProgress)

	// Concurrency overrides the transfer's concurrency limits. The zero
	// value means defaults.
	Concurrency VolumeConcurrencyOptions

	// SourceURI records where the tree came from, and is inside the bytes
	// the version's digest covers: two pushes of identical trees from
	// different paths are different versions. Empty derives it from
	// SourceDir, which means a push from a different absolute path publishes
	// a new version of an unchanged tree. Set it to a stable string to avoid
	// that.
	SourceURI string
}

// PushVolumeResult is what a push published.
type PushVolumeResult struct {
	// VersionRef is the volume pinned to the version this push published,
	// which is what to pull to get this exact tree back. Its Digest is the
	// complete sixty-four hex digits, never a prefix: an unkeyed BLAKE3 hash
	// with a 32-byte output over the manifest's content bytes.
	VersionRef VolumeRef

	// Sequence is the volume's snapshot sequence at this publish.
	Sequence int64

	// HeadUpdated reports whether this push moved head. It is false when
	// head already pointed at this exact version, which is what re-pushing
	// an unchanged tree does — so false does not mean untagged refs resolve
	// elsewhere, only that nothing had to move.
	HeadUpdated bool

	// HeadMoveDenied reports that the push did not ask to move head, because
	// the credential's grants do not cover it. The version was published and
	// can be reached by digest or tag; what did not happen is head moving to
	// it.
	//
	// Not expected to occur with a credential obtained the way this client
	// obtains one. The exchange grants push and tag together or refuses
	// outright, and the credential it mints covers every volume and tag in
	// the namespaces it names — so a credential that can push can also move
	// head. The field describes a real state of the underlying protocol,
	// which admits credentials minted other ways, and reports what this
	// client actually asked for rather than asserting what the service
	// would allow.
	HeadMoveDenied bool

	TagsApplied []string

	// Files and Bytes are what the source tree held.
	Files int64
	Bytes int64

	// TransferredBytes is total observed chunk payload for this transfer,
	// available even when no progress callback is supplied.
	// It follows the accounting semantics of VolumeProgress.TransferredBytes.
	TransferredBytes int64

	// Chunks counts every object the push accounted for, and Unique, Reused,
	// and Existing partition it. Reused never reached the network, because a
	// previous version or an earlier file in the same push already had those
	// bytes; Existing was sent and the service already had it.
	Chunks   int64
	Unique   int64
	Reused   int64
	Existing int64
}

// PullVolumeOptions configures [ManagementClient.PullVolume].
type PullVolumeOptions struct {
	// Ref names what to download. A bare volume takes the version head points
	// at; a tag or a digest names one point. Whatever it names is resolved once
	// and pinned, so a tag that moves partway through cannot produce a tree
	// assembled from two versions.
	//
	// A path on the ref narrows the download to that path, and does so by
	// being treated exactly as though it had been added to Include: it is
	// volume-root-relative, and giving both a path and Include entries selects
	// the union of them rather than looking for Include entries beneath the
	// path. [VolumeRef.Path] of "/" narrows nothing, being the whole tree.
	//
	// Narrowing does not move anything: an entry lands at its own path within
	// the volume, under DestDir, so a ref of "bdn:weights/llama/config/x.json"
	// writes "<DestDir>/config/x.json" and creates the directories above it.
	// A partial pull therefore lays out exactly as the whole volume would,
	// which is what lets two of them into one directory compose. Directories
	// above the narrowing keep their recorded modes where the volume records
	// them and take 0755 where it does not.
	//
	// Use [ParseVolumeRef] to read one from a string.
	Ref VolumeRef

	// Hosting chooses where the volume is read from, as for
	// [PushVolumeOptions.Hosting].
	Hosting VolumeHosting

	// DestDir is where the tree ends up. Unless Overwrite is set it must not
	// exist or must be empty, and the tree is assembled beside it and moved
	// into place only once it is complete.
	//
	// Exactly one of DestDir and EntryHandler is set.
	DestDir string

	// EntryHandler receives every selected entry instead of anything being
	// written to disk, which is what reproducing a version somewhere that is
	// not a filesystem looks like: an archive, a stream, another store.
	//
	// Entries arrive one at a time, in path order, so a directory always
	// precedes what is under it and a subtree is contiguous. Directories and
	// symlinks are included; see [VolumePulledEntry.Reader] for what they
	// read as. Returning an error stops the pull and is what it returns.
	//
	// Because there is no destination directory, Overwrite and Restart do not
	// apply and are refused. A file's chunks are prefetched concurrently within
	// the operation and byte limits, verified, and delivered in file order.
	//
	// ctx is the one driving the pull, so it carries the caller's values and
	// is cancelled with it.
	EntryHandler func(ctx context.Context, entry VolumePulledEntry) error

	// Overwrite writes into an existing DestDir in place. Files already
	// there that the volume does not describe are left alone; a failed
	// download leaves a partly written directory rather than an untouched
	// one.
	Overwrite bool

	// Include narrows the download to named entries. Each is an exact path
	// or a directory whose contents are wanted, matched on slash boundaries,
	// and each is relative to the volume's root whatever else is set. One that
	// matches nothing fails the download rather than silently producing less
	// than was asked for. Empty downloads the whole volume, unless Ref carries
	// a path, which narrows the same way; see [PullVolumeOptions.Ref].
	Include []string

	// Restart discards a partly downloaded tree from an earlier attempt
	// instead of continuing it.
	Restart bool

	// StripRefPath makes DestDir stand for the directory Ref's path names, so
	// that directory's contents land directly in DestDir rather than under the
	// chain of directories that led to them. Pulling
	// "bdn:weights/llama/config/models" into "./out" writes
	// "./out/gpt2.json" with it set, and "./out/config/models/gpt2.json"
	// without it.
	//
	// Requires a path on Ref, since without one there is nothing for DestDir
	// to stand for. It changes only the layout, never what is downloaded.
	//
	// A symlink under the path whose target resolves outside it is refused:
	// stripping makes DestDir a subtree of the volume, and a link reaching
	// above that subtree is not the link the volume records. Entries selected
	// by Include from outside the path are refused for the same reason.
	StripRefPath bool

	// Hasher returns an unkeyed BLAKE3 hash with a 32-byte digest. Required:
	// every chunk is verified against the digest recorded for it, and
	// continuing an interrupted download works by hashing what is already on
	// disk. It is supplied here so this module carries no hashing library of
	// its own, and getting it wrong fails every verification. Both common
	// libraries produce the right hash when told the size explicitly or by
	// default:
	//
	//	github.com/zeebo/blake3:   func() hash.Hash { return blake3.New() }
	//	lukechampine.com/blake3:   func() hash.Hash { return blake3.New(32, nil) }
	//
	// A 64-byte extended output is the mistake to watch for; the hasher is
	// checked against the published test vectors before a transfer starts.
	Hasher func() hash.Hash

	// Store reads the volume's objects. Required: the service compresses
	// what it stores at its own discretion, so a reader has to be able to
	// download and decompress whatever comes back.
	Store VolumeObjectStore

	// Progress is called as the download proceeds, never concurrently with
	// itself.
	Progress func(VolumeProgress)

	// Concurrency overrides the transfer's concurrency limits. The zero
	// value means defaults.
	Concurrency VolumeConcurrencyOptions
}

// PullVolumeResult is what a download produced.
type PullVolumeResult struct {
	// VersionRef is the volume pinned to the version that was downloaded,
	// which is the form to quote to get this exact tree again. Its Digest is
	// the complete sixty-four hex digits, never a prefix: an unkeyed BLAKE3
	// hash with a 32-byte output over the manifest's content bytes. It
	// carries no path whatever narrowed the download.
	VersionRef VolumeRef

	// Files and Bytes are what was written.
	Files int64
	Bytes int64

	// TransferredBytes is total observed chunk payload for this transfer,
	// available even when no progress callback is supplied.
	// It follows the accounting semantics of VolumeProgress.TransferredBytes.
	TransferredBytes int64

	// SelectedFiles and TotalFiles report what Include narrowed to. They are
	// equal when the whole volume was downloaded.
	SelectedFiles int64
	TotalFiles    int64

	// ChunksFetched and ChunksReused partition the chunks. Reused were
	// already on disk with the right contents, from an earlier attempt.
	ChunksFetched int64
	ChunksReused  int64

	// Warnings are the containment findings that did not stop the download —
	// a dangling link, a link through a file, an entry whose parent has no
	// record, a root-anchored path normalized on the way out. Volumes
	// published before the containment rule carry these; they are written
	// out faithfully and reported here rather than silently.
	Warnings []VolumeWarning
}

// FetchVolumeManifestOptions describes a manifest read.
type FetchVolumeManifestOptions struct {
	// Ref names the version to read. A bare volume reads the version head
	// points at; a tag or a digest names one point.
	//
	// A path on the ref narrows the read to the entries at or under it,
	// matched on slash boundaries, and a path naming nothing yields no entries
	// rather than an error. [VolumeRef.Path] of "/" narrows nothing, being the
	// whole tree.
	//
	// Use [ParseVolumeRef] to read one from a string.
	Ref VolumeRef

	// Hosting chooses where the volume is read from, as for
	// [PushVolumeOptions.Hosting].
	Hosting VolumeHosting

	// EntryFilter keeps the entries it returns true for and drops the rest.
	// Nil keeps everything, which is the whole version and can be very large:
	// a manifest carries one entry per file, directory, and symlink.
	//
	// It narrows what is HELD, never what is read: a version's digest covers
	// the whole manifest, so the document is downloaded and verified either
	// way, and a filter buys memory rather than time. Entries arrive in the
	// order the manifest carried them rather than the sorted order they are
	// returned in, so a filter must decide on the entry in front of it without
	// depending on entries it has not seen.
	//
	// A path on Ref narrows as well, and the two compose: an entry is kept
	// when it is under the path and this returns true for it.
	//
	// ctx is the one driving the read, so it carries the caller's values and
	// is cancelled with it.
	EntryFilter func(ctx context.Context, entry VolumeEntry) bool

	// Hasher returns an unkeyed BLAKE3 hash with a 32-byte digest. Required:
	// the manifest is verified against the digest the version resolved to, and
	// nothing about the tree is reported before that check passes. See
	// [PullVolumeOptions.Hasher] for what to pass.
	Hasher func() hash.Hash

	// Store reads the volume's objects. Required: a manifest is an object like
	// any other, and the service compresses what it stores at its own
	// discretion, so a reader has to be able to download and decompress
	// whatever comes back.
	Store VolumeObjectStore
}

// VolumeManifest is what one version of a volume holds.
type VolumeManifest struct {
	// VersionRef is the volume pinned to the version that was read, carrying
	// no path, so naming one of the entries below is an assignment:
	//
	//	ref := manifest.VersionRef
	//	ref.Path = manifest.Entries[0].Path
	//
	// It is the form to quote to read this exact version again. Its Digest is
	// the complete sixty-four hex digits, never a prefix: an unkeyed BLAKE3
	// hash with a 32-byte output over the manifest's content bytes.
	VersionRef VolumeRef

	// EntryCount and TotalSize describe the WHOLE version, as the manifest
	// itself accounts for it, whatever a filter or a ref path narrowed the
	// entries below to. That is what they are for: with a narrowing they
	// cannot be recovered from Entries, and recovering them would mean
	// holding every entry, which is what narrowing avoids. TotalSize sums the
	// files; directories and symlinks have no size of their own.
	EntryCount int64
	TotalSize  int64

	// Entries are the entries that survived the narrowing, in path order:
	// every entry follows its parent and a subtree is contiguous, so one pass
	// can list a directory's children or walk a tree. A directory implied only
	// by the paths beneath it is not an entry of its own.
	Entries []VolumeEntry
}

// VolumeErrorReason is the stable constant naming what specifically went
// wrong with a volume operation. It mirrors the service's own reason strings,
// so a reason the service adds tomorrow flows through a [VolumeError] without
// new API here — the constants below are the ones a caller has a reason to
// branch on, not the whole registry.
type VolumeErrorReason string

const (
	// VolumeErrorReasonUploadSessionExpired means the push outlived its
	// session. There is no way to extend one, so the work has to start over.
	VolumeErrorReasonUploadSessionExpired VolumeErrorReason = "UPLOAD_SESSION_EXPIRED"

	// VolumeErrorReasonCASConflict means someone else published while this
	// push was running: the view of the volume was stale.
	VolumeErrorReasonCASConflict VolumeErrorReason = "CAS_CONFLICT"

	VolumeErrorReasonNotFound           VolumeErrorReason = "NOT_FOUND"
	VolumeErrorReasonPermissionDenied   VolumeErrorReason = "PERMISSION_DENIED"
	VolumeErrorReasonAmbiguousPrefix    VolumeErrorReason = "AMBIGUOUS_PREFIX"
	VolumeErrorReasonRateLimited        VolumeErrorReason = "RATE_LIMITED"
	VolumeErrorReasonChunkTooLarge      VolumeErrorReason = "CHUNK_TOO_LARGE"
	VolumeErrorReasonManifestTooLarge   VolumeErrorReason = "MANIFEST_TOO_LARGE"
	VolumeErrorReasonServiceUnavailable VolumeErrorReason = "UNAVAILABLE"
)

// VolumeError is what a volume operation returns when the volume service
// refused or failed it. Match with errors.As:
//
//	var ve *client.VolumeError
//	if errors.As(err, &ve) && ve.Reason == client.VolumeErrorReasonCASConflict { ... }
//
// Errors that are not the service's own — a local filesystem failure, a
// cancelled context, a malformed response — come back as themselves,
// wrapped with context, not as a VolumeError with an invented reason.
type VolumeError struct {
	// Reason is the stable constant to branch on. A message is for humans
	// and changes between releases.
	Reason VolumeErrorReason

	// Message is the service's human-readable description.
	Message string

	// Err is the underlying error, when there is one.
	Err error
}

func (e *VolumeError) Error() string {
	if e.Message != "" {
		return string(e.Reason) + ": " + e.Message
	}
	return string(e.Reason)
}

func (e *VolumeError) Unwrap() error {
	return e.Err
}

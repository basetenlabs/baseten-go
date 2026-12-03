package client

import (
	"net/http"
	"strings"

	"github.com/basetenlabs/baseten-go/client/managementapi"
)

// ManagementClientOptions configures a ManagementClient.
type ManagementClientOptions struct {
	// APIKey is the Baseten API key used for authentication. Exactly one of
	// APIKey, Credentials, and DeferAuth is required.
	APIKey string

	// Credentials supplies short-lived access tokens instead of an API key,
	// for example [WorkloadIdentityCredentials]. A token is fetched for every
	// request, so long-running operations survive token refresh.
	Credentials Credentials

	// BaseURL overrides the default management API base URL. If empty,
	// "https://api.baseten.co" is used.
	BaseURL string

	// HTTPClient overrides the default HTTP client. If nil,
	// [NewDefaultHTTPClient] is used, which does not follow redirects. A
	// custom client should also not follow redirects.
	//
	// Volume transfers use this client too, and lean on http.Client's
	// contract that Do closes the request body even on error: an
	// implementation that never closes it hangs an upload rather than
	// leaking the buffer behind it. Any real transport already complies.
	HTTPClient interface {
		Do(*http.Request) (*http.Response, error)
	}

	// DeferAuth, when true, skips the APIKey requirement and does not set
	// any Authorization header. The caller is expected to provide an
	// HTTPClient that injects the appropriate auth header (e.g. via a
	// custom RoundTripper). This is intended for CLI use where auth may
	// come from OAuth tokens or other credential sources.
	DeferAuth bool

	// Headers are added to every request. The map is cloned at construction,
	// so later mutations by the caller do not affect the live client.
	Headers http.Header

	// VolumeTokenProvider supplies the tokens volume pushes, pulls, and
	// manifest fetches send to the volume API, for example to reuse tokens
	// across processes. If nil, [DefaultVolumeTokenProvider] is used.
	//
	// Unstable: volume token exchange may be replaced by the volume API
	// accepting Baseten access tokens directly, so this may change or be
	// removed in any version.
	VolumeTokenProvider VolumeTokenProvider

	// DriveTokenProvider supplies the tokens drive requests send, for example
	// to reuse tokens across processes. If nil, [DefaultDriveTokenProvider] is
	// used.
	//
	// Unstable: drives currently authenticate differently from the rest of
	// the management API, so this may change or be removed in any version.
	DriveTokenProvider DriveTokenProvider
}

// ManagementClient provides access to the Baseten management API.
type ManagementClient struct {
	api    *managementapi.Client
	drives *DriveClient

	// volumeTokenProvider is the configured provider, nil for the default.
	volumeTokenProvider VolumeTokenProvider
}

// NewManagementClient creates a new ManagementClient.
func NewManagementClient(opts ManagementClientOptions) (*ManagementClient, error) {
	if err := validateAuthOptions(opts.APIKey, opts.Credentials, opts.DeferAuth, opts.Headers); err != nil {
		return nil, err
	}

	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.baseten.co"
	}

	var httpClient httpDoer = opts.HTTPClient
	if httpClient == nil {
		httpClient = NewDefaultHTTPClient()
	}
	if opts.Credentials != nil {
		doer, err := newBearerAuthDoer(httpClient, opts.Credentials, baseURL)
		if err != nil {
			return nil, err
		}
		httpClient = doer
	}

	headers := opts.Headers.Clone()
	if headers == nil {
		headers = http.Header{}
	}
	if opts.APIKey != "" {
		headers.Set("Authorization", "Bearer "+opts.APIKey)
	}
	ApplyUserAgentHeader(headers)

	api := &managementapi.Client{
		BaseURL:    baseURL,
		HTTPClient: httpClient,
		Headers:    headers,
	}
	c := &ManagementClient{
		api:                 api,
		volumeTokenProvider: opts.VolumeTokenProvider,
	}
	c.drives = newDriveClient(c, opts.DriveTokenProvider)
	return c, nil
}

// API returns the underlying generated management API client. The generated
// API surface is not covered by Go compatibility guarantees and may change
// between versions.
func (c *ManagementClient) API() *managementapi.Client {
	return c.api
}

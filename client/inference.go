package client

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/basetenlabs/baseten-go/client/inferenceapi"
)

// InferenceClientOptions configures an InferenceClient.
type InferenceClientOptions struct {
	// APIKey is the Baseten API key used for authentication. Exactly one of
	// APIKey, Credentials, and DeferAuth is required.
	APIKey string

	// Credentials supplies short-lived access tokens instead of an API key,
	// for example [WorkloadIdentityCredentials]. A token is fetched for every
	// request, so long-running operations survive token refresh.
	Credentials Credentials

	// ModelID is the model to target. Mutually exclusive with ChainID.
	ModelID string

	// ChainID is the chain to target. Mutually exclusive with ModelID.
	ChainID string

	// Environment is the optional regional environment slug (e.g. "prod-us")
	// that selects a regional deployment. Leave empty for the default region.
	// See https://docs.baseten.co/deployment/environments#regional-environments.
	Environment string

	// BaseURL overrides the computed inference API base URL. Mutually exclusive
	// with ModelID, ChainID, and Environment.
	BaseURL string

	// HTTPClient overrides the default HTTP client. If nil,
	// [NewDefaultHTTPClient] is used, which does not follow redirects. A
	// custom client should also not follow redirects.
	HTTPClient interface {
		Do(*http.Request) (*http.Response, error)
	}

	// DeferAuth, when true, skips the APIKey requirement and does not set
	// any Authorization header. The caller is expected to provide an
	// HTTPClient that injects the appropriate auth header.
	DeferAuth bool

	// Headers are added to every request. The map is cloned at construction,
	// so later mutations by the caller do not affect the live client.
	Headers http.Header
}

// InferenceClient provides access to the Baseten inference API for a specific
// model or chain.
type InferenceClient struct {
	api *inferenceapi.Client
}

// hostLabelPart matches what may be joined into a DNS label of the inference
// host.
var hostLabelPart = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

// hostNameWithPort matches a host name with an optional port.
var hostNameWithPort = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*(:[0-9]{1,5})?$`)

const maxHostLabelLength = 63

// checkHostLabelPart rejects a model ID, chain ID or environment that holds
// anything a DNS label may not. The three are joined into one label of the
// inference host, so a ".", "/", "?", "#", "@" or ":" in one of them could
// move the request, and the credential sent with it, to another host.
func checkHostLabelPart(name, value string) error {
	if !hostLabelPart.MatchString(value) {
		return fmt.Errorf("%s must contain only letters, digits and hyphens, and must not start or end with a hyphen: %q", name, value)
	}
	return nil
}

// InferenceClientHost computes the inference API host (no scheme) from the
// given options. Exactly one of modelID or chainID must be non-empty.
// modelID, chainID and environment may contain only letters, digits and
// hyphens. environment is the optional regional environment slug (e.g. "prod-us")
// that selects a regional deployment; leave empty for the default region.
// See https://docs.baseten.co/deployment/environments#regional-environments.
// rootApiHost defaults to "api.baseten.co" when empty; otherwise it must be a
// host name, optionally followed by a port.
func InferenceClientHost(modelID, chainID, environment, rootApiHost string) (string, error) {
	if modelID == "" && chainID == "" {
		return "", fmt.Errorf("one of model ID or chain ID must be set")
	}
	if modelID != "" && chainID != "" {
		return "", fmt.Errorf("model ID and chain ID are mutually exclusive")
	}
	if rootApiHost == "" {
		rootApiHost = "api.baseten.co"
	} else if !hostNameWithPort.MatchString(rootApiHost) {
		return "", fmt.Errorf("root API host must be a host name, optionally followed by a port: %q", rootApiHost)
	}
	entity := "model-" + modelID
	if chainID != "" {
		entity = "chain-" + chainID
		if err := checkHostLabelPart("chain ID", chainID); err != nil {
			return "", err
		}
	} else if err := checkHostLabelPart("model ID", modelID); err != nil {
		return "", err
	}
	if environment != "" {
		if err := checkHostLabelPart("environment", environment); err != nil {
			return "", err
		}
		entity += "-" + environment
	}
	if len(entity) > maxHostLabelLength {
		return "", fmt.Errorf("host label %q is longer than %d characters", entity, maxHostLabelLength)
	}
	return entity + "." + rootApiHost, nil
}

// InferenceClientDefaultBaseURL computes the default inference API base URL
// from the given options. Exactly one of modelID or chainID must be non-empty.
func InferenceClientDefaultBaseURL(modelID, chainID, environment string) (string, error) {
	host, err := InferenceClientHost(modelID, chainID, environment, "")
	if err != nil {
		return "", err
	}
	return "https://" + host, nil
}

// NewInferenceClient creates a new InferenceClient.
func NewInferenceClient(opts InferenceClientOptions) (*InferenceClient, error) {
	if err := validateAuthOptions(opts.APIKey, opts.Credentials, opts.DeferAuth, opts.Headers); err != nil {
		return nil, err
	}

	var baseURL string
	if opts.BaseURL != "" {
		if opts.ModelID != "" || opts.ChainID != "" || opts.Environment != "" {
			return nil, fmt.Errorf("BaseURL is mutually exclusive with ModelID, ChainID, and Environment")
		}
		baseURL = strings.TrimRight(opts.BaseURL, "/")
	} else {
		var err error
		baseURL, err = InferenceClientDefaultBaseURL(opts.ModelID, opts.ChainID, opts.Environment)
		if err != nil {
			return nil, err
		}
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

	return &InferenceClient{api: &inferenceapi.Client{
		BaseURL:    baseURL,
		HTTPClient: httpClient,
		Headers:    headers,
	}}, nil
}

// API returns the underlying generated inference API client. The generated
// API surface is not covered by Go compatibility guarantees and may change
// between versions.
func (c *InferenceClient) API() *inferenceapi.Client {
	return c.api
}

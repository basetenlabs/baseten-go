package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/basetenlabs/baseten-go/client/managementapi"
)

// Status is the status of a sandbox. Other values may be added, so do not
// treat the constants as exhaustive.
type Status string

// Values for Status.
const (
	StatusDeploying    Status = "DEPLOYING"
	StatusDeployed     Status = "DEPLOYED"
	StatusFailed       Status = "FAILED"
	StatusTerminated   Status = "TERMINATED"
	StatusDeleting     Status = "DELETING"
	StatusDeactivating Status = "DEACTIVATING"
	StatusDeactivated  Status = "DEACTIVATED"
	StatusBuilding     Status = "BUILDING"
	StatusUploading    Status = "UPLOADING"
	StatusArchiving    Status = "ARCHIVING"
	StatusArchived     Status = "ARCHIVED"
	StatusUnarchiving  Status = "UNARCHIVING"
)

// Info is a sandbox's record.
type Info struct {
	// Name is the sandbox's unique name.
	Name string

	// URL is the base URL of the sandbox's execution API. Empty until the
	// server assigns one.
	URL string

	// Status is the sandbox's status.
	Status Status

	// Image is the image reference, including its tag.
	Image string

	// Memory is the memory allocation in megabytes.
	Memory int

	// CPU is the number of vCPUs the sandbox runs with.
	CPU int

	// Region is where the sandbox runs.
	Region string

	// Envs are the environment variables injected into the sandbox, by name.
	// Secret values come back masked, so sending them back in an update
	// overwrites the real values with the mask.
	Envs map[string]EnvValue

	// Labels are the key-value pairs for organizing and filtering.
	Labels map[string]string

	// ExternalID is the caller-owned identifier for external lookups.
	ExternalID string

	// Lifecycle is when the sandbox expires, nil when it has no lifecycle.
	Lifecycle *Lifecycle

	// Ports are the ports the sandbox exposes.
	Ports []Port

	// FileSystem is the sandbox's filesystem configuration, nil when it has
	// none.
	FileSystem *FileSystem

	// Volumes are the persistent volumes mounted in the sandbox.
	Volumes []VolumeMount

	// Network is the sandbox's outbound network configuration, nil when it
	// has none. Proxy routing secrets are never returned.
	Network *Network

	// CreatedAt is when the sandbox was created.
	CreatedAt time.Time

	// UpdatedAt is when the sandbox was last updated, zero when it never was.
	UpdatedAt time.Time

	// CreatedBy is who created the sandbox.
	CreatedBy string

	// UpdatedBy is who last updated the sandbox.
	UpdatedBy string

	// LastUsedAt is when the sandbox was last used, zero when it never was.
	LastUsedAt time.Time

	// ExpiresIn is how long until the sandbox expires, zero when it does not.
	ExpiresIn time.Duration
}

// EnvValue is the value of one environment variable.
type EnvValue struct {
	// Value of the variable.
	Value string

	// NonSecret marks the value as not secret, so it is returned unmasked.
	// False, the default, keeps it secret.
	NonSecret bool
}

// Lifecycle is when a sandbox expires and how long it is kept afterwards.
type Lifecycle struct {
	// ExpirationPolicies are the rules for when the sandbox expires.
	ExpirationPolicies []ExpirationPolicy

	// TerminatedRetention is how long a terminated sandbox is kept before it
	// is deleted. Zero uses the server's default.
	TerminatedRetention time.Duration
}

// ExpirationPolicyType is the kind of an expiration policy. Other values may
// be added, so do not treat the constants as exhaustive.
type ExpirationPolicyType string

// Values for ExpirationPolicyType.
const (
	// ExpirationPolicyTypeTTLIdle expires the sandbox after it has been idle
	// for [ExpirationPolicy.After].
	ExpirationPolicyTypeTTLIdle ExpirationPolicyType = "TTL_IDLE"

	// ExpirationPolicyTypeTTLMaxAge expires the sandbox
	// [ExpirationPolicy.After] its creation.
	ExpirationPolicyTypeTTLMaxAge ExpirationPolicyType = "TTL_MAX_AGE"

	// ExpirationPolicyTypeDate expires the sandbox at [ExpirationPolicy.At].
	ExpirationPolicyTypeDate ExpirationPolicyType = "DATE"
)

// ExpirationAction is what happens when a sandbox expires. Other values may
// be added, so do not treat the constants as exhaustive.
type ExpirationAction string

// Values for ExpirationAction.
const (
	// ExpirationActionDelete deletes the sandbox.
	ExpirationActionDelete ExpirationAction = "DELETE"
)

// ExpirationPolicy is one rule for when a sandbox expires.
type ExpirationPolicy struct {
	// Type is the kind of policy, which decides whether After or At applies.
	Type ExpirationPolicyType

	// After is the duration for [ExpirationPolicyTypeTTLIdle] and
	// [ExpirationPolicyTypeTTLMaxAge].
	After time.Duration

	// At is the time for [ExpirationPolicyTypeDate].
	At time.Time

	// Action is what happens on expiry. Empty sends [ExpirationActionDelete].
	Action ExpirationAction
}

// PortProtocol is the protocol of a port. Other values may be added, so do
// not treat the constants as exhaustive.
type PortProtocol string

// Values for PortProtocol.
const (
	PortProtocolHTTP PortProtocol = "HTTP"
	PortProtocolTCP  PortProtocol = "TCP"
	PortProtocolUDP  PortProtocol = "UDP"
	PortProtocolTLS  PortProtocol = "TLS"
)

// Port is a port a sandbox exposes.
type Port struct {
	// Target is the port number in the sandbox.
	Target int

	// Name is the port's name.
	Name string

	// Protocol is the port's protocol. Empty uses the server's default.
	Protocol PortProtocol
}

// FileSystem is a sandbox's filesystem configuration. It is set at creation
// and cannot be updated. The filesystem is held in memory, so files written
// count against the sandbox's memory.
type FileSystem struct {
	// MaxMemoryUsage is the most memory the filesystem can use, as a
	// percentage of the sandbox's memory such as "80%" or a size such as
	// "2Gi". Cannot be combined with MaxMemoryUsageMegabytes. Both empty
	// uses the server's default of 80%.
	MaxMemoryUsage string

	// MaxMemoryUsageMegabytes is the most memory the filesystem can use, in
	// megabytes. Cannot be combined with MaxMemoryUsage.
	MaxMemoryUsageMegabytes int
}

// VolumeMount mounts a persistent volume, from [Client.Volumes], in a
// sandbox. It is set at creation and cannot be updated.
type VolumeMount struct {
	// Name is the volume's name. Required.
	Name string

	// MountPath is the absolute path the volume is mounted at. Required.
	MountPath string

	// ReadOnly mounts the volume read-only.
	ReadOnly bool
}

// Network is a sandbox's outbound network configuration: a firewall and the
// platform proxy that HTTP traffic goes through. It is set at creation and
// cannot be updated.
type Network struct {
	// Firewall restricts the sandbox's outbound traffic, nil for no
	// restriction.
	Firewall *NetworkFirewall

	// Proxy configures the platform proxy, nil when it is not configured.
	Proxy *NetworkProxy
}

// NetworkFirewallRuleset is a set of firewall rules. Other values may be added,
// so do not treat the constants as exhaustive.
type NetworkFirewallRuleset string

// Values for NetworkFirewallRuleset.
const (
	// NetworkFirewallRulesetDefault applies no restriction.
	NetworkFirewallRulesetDefault NetworkFirewallRuleset = "default"

	// NetworkFirewallRulesetProxy allows outbound traffic only to the platform
	// proxy, plus DNS and the platform's own traffic. Enforced on the host, so
	// a process that ignores the proxy settings cannot bypass it. Requires
	// [Network.Proxy].
	NetworkFirewallRulesetProxy NetworkFirewallRuleset = "proxy"
)

// NetworkFirewall restricts a sandbox's outbound traffic.
type NetworkFirewall struct {
	// Rulesets are the rulesets to apply, at least one.
	Rulesets []NetworkFirewallRuleset
}

// NetworkProxy configures the platform proxy a sandbox's HTTP traffic goes
// through. Domains may use wildcards, such as *.example.com.
type NetworkProxy struct {
	// AllowedDomains, when set, are the only domains the sandbox can reach.
	// Cannot be combined with ForbiddenDomains.
	AllowedDomains []string

	// ForbiddenDomains, when set, are the domains the sandbox cannot reach.
	// Cannot be combined with AllowedDomains.
	ForbiddenDomains []string

	// Bypass are the domains reached directly instead of through the proxy,
	// through NO_PROXY. Localhost, private address ranges, 169.254.169.254,
	// .local, and .internal are always bypassed.
	Bypass []string

	// Routing are the rules that add headers and body fields to requests.
	Routing []NetworkProxyRoutingRule
}

// NetworkProxyRoutingRule adds headers and body fields to the proxied requests
// to some destinations. Header and body values may reference the rule's secrets
// as {{SECRET:name}}, which the proxy replaces with the secret's value, so the
// sandbox never sees it.
type NetworkProxyRoutingRule struct {
	// Destinations are the domains the rule applies to. ["*"] applies it to
	// every destination.
	Destinations []string

	// Headers are the headers to add, by name.
	Headers map[string]string

	// Body are the JSON body fields to add, by name.
	Body map[string]string

	// Secrets are the values {{SECRET:name}} references resolve to, by name.
	// They are write-only: the server stores them encrypted and never returns
	// them, so they are always empty in [Info.Network].
	Secrets map[string]string
}

func infoFromAPI(sandbox *managementapi.Sandbox) (Info, error) {
	info := Info{
		Name:       deref(sandbox.Name),
		URL:        deref(sandbox.Url),
		Status:     Status(sandbox.Status),
		Image:      deref(sandbox.Image),
		Memory:     deref(sandbox.Memory),
		CPU:        deref(sandbox.Cpu),
		Region:     deref(sandbox.Region),
		Envs:       envsFromAPI(deref(sandbox.Envs)),
		Labels:     map[string]string{},
		ExternalID: deref(sandbox.ExternalId),
		Ports:      portsFromAPI(deref(sandbox.Ports)),
		Volumes:    volumeMountsFromAPI(deref(sandbox.Volumes)),
		Network:    networkFromAPI(sandbox.Network),
		CreatedAt:  deref(sandbox.CreatedAt),
		UpdatedAt:  deref(sandbox.UpdatedAt),
		CreatedBy:  deref(sandbox.CreatedBy),
		UpdatedBy:  deref(sandbox.UpdatedBy),
		LastUsedAt: deref(sandbox.LastUsedAt),
		ExpiresIn:  time.Duration(deref(sandbox.ExpiresIn)) * time.Second,
	}
	for key, value := range deref(sandbox.Labels) {
		info.Labels[key] = value
	}
	if sandbox.Lifecycle != nil {
		lifecycle, err := lifecycleFromAPI(sandbox.Lifecycle)
		if err != nil {
			return Info{}, err
		}
		info.Lifecycle = &lifecycle
	}
	if sandbox.Filesystem != nil {
		fileSystem, err := fileSystemFromAPI(sandbox.Filesystem)
		if err != nil {
			return Info{}, err
		}
		info.FileSystem = &fileSystem
	}
	return info, nil
}

// envsToAPI sends the variables sorted by name, so a request is the same for
// the same map.
func envsToAPI(envs map[string]EnvValue) *[]managementapi.SandboxEnv {
	if envs == nil {
		return nil
	}
	result := make([]managementapi.SandboxEnv, 0, len(envs))
	for _, name := range slices.Sorted(maps.Keys(envs)) {
		env := envs[name]
		secret := !env.NonSecret
		result = append(result, managementapi.SandboxEnv{Name: &name, Value: &env.Value, Secret: &secret})
	}
	return &result
}

func envsFromAPI(envs []managementapi.SandboxEnv) map[string]EnvValue {
	result := make(map[string]EnvValue, len(envs))
	for _, env := range envs {
		if env.Name == nil {
			continue
		}
		// Unset means secret, the server's default.
		result[*env.Name] = EnvValue{Value: deref(env.Value), NonSecret: env.Secret != nil && !*env.Secret}
	}
	return result
}

func labelsToAPI(labels map[string]string) *managementapi.SandboxMetadataLabels {
	if labels == nil {
		return nil
	}
	result := managementapi.SandboxMetadataLabels(labels)
	return &result
}

// expirationPolicyWire is every expiration policy's shape on the wire. The
// generated union has one type per policy, each allowing only the known
// values, while unknown types and actions must pass through.
type expirationPolicyWire struct {
	Type   string `json:"type"`
	Action string `json:"action"`
	Value  string `json:"value"`
}

func lifecycleToAPI(lifecycle *Lifecycle) (*managementapi.SandboxLifecycle, error) {
	if lifecycle == nil {
		return nil, nil
	}
	result := &managementapi.SandboxLifecycle{}
	if lifecycle.TerminatedRetention != 0 {
		retention := formatDuration(lifecycle.TerminatedRetention)
		result.TerminatedRetention = &retention
	}
	if lifecycle.ExpirationPolicies != nil {
		policies := make([]managementapi.SandboxExpirationPolicy, 0, len(lifecycle.ExpirationPolicies))
		for _, policy := range lifecycle.ExpirationPolicies {
			wire := expirationPolicyWire{Type: string(policy.Type), Action: string(policy.Action)}
			if wire.Action == "" {
				wire.Action = string(ExpirationActionDelete)
			}
			if policy.Type == ExpirationPolicyTypeDate {
				wire.Value = policy.At.Format(time.RFC3339Nano)
			} else {
				wire.Value = formatDuration(policy.After)
			}
			raw, err := json.Marshal(wire)
			if err != nil {
				return nil, err
			}
			var apiPolicy managementapi.SandboxExpirationPolicy
			if err := apiPolicy.UnmarshalJSON(raw); err != nil {
				return nil, err
			}
			policies = append(policies, apiPolicy)
		}
		result.ExpirationPolicies = &policies
	}
	return result, nil
}

func lifecycleFromAPI(lifecycle *managementapi.SandboxLifecycle) (Lifecycle, error) {
	var result Lifecycle
	if retention := deref(lifecycle.TerminatedRetention); retention != "" {
		d, err := parseDuration(retention, "lifecycle terminated retention")
		if err != nil {
			return Lifecycle{}, err
		}
		result.TerminatedRetention = d
	}
	for _, apiPolicy := range deref(lifecycle.ExpirationPolicies) {
		raw, err := apiPolicy.MarshalJSON()
		if err != nil {
			return Lifecycle{}, err
		}
		var wire expirationPolicyWire
		if err := json.Unmarshal(raw, &wire); err != nil {
			return Lifecycle{}, err
		}
		policy := ExpirationPolicy{Type: ExpirationPolicyType(wire.Type), Action: ExpirationAction(wire.Action)}
		if policy.Type == ExpirationPolicyTypeDate {
			if policy.At, err = time.Parse(time.RFC3339Nano, wire.Value); err != nil {
				return Lifecycle{}, fmt.Errorf("DATE expiration policy is not a valid time: %q", wire.Value)
			}
		} else if policy.After, err = parseDuration(wire.Value, wire.Type+" expiration policy"); err != nil {
			return Lifecycle{}, err
		}
		result.ExpirationPolicies = append(result.ExpirationPolicies, policy)
	}
	return result, nil
}

func portsToAPI(ports []Port) *managementapi.SandboxPorts {
	if ports == nil {
		return nil
	}
	result := make(managementapi.SandboxPorts, 0, len(ports))
	for _, port := range ports {
		result = append(result, managementapi.SandboxPort{
			Target:   port.Target,
			Name:     optional(port.Name),
			Protocol: optional(managementapi.SandboxPortProtocol(port.Protocol)),
		})
	}
	return &result
}

func portsFromAPI(ports []managementapi.SandboxPort) []Port {
	result := make([]Port, 0, len(ports))
	for _, port := range ports {
		result = append(result, Port{
			Target:   port.Target,
			Name:     deref(port.Name),
			Protocol: PortProtocol(deref(port.Protocol)),
		})
	}
	return result
}

func fileSystemToAPI(fileSystem *FileSystem) (*managementapi.SandboxFilesystem, error) {
	if fileSystem == nil {
		return nil, nil
	}
	var usage managementapi.SandboxFilesystem_MaxMemoryUsage
	var err error
	switch {
	case fileSystem.MaxMemoryUsage != "" && fileSystem.MaxMemoryUsageMegabytes != 0:
		return nil, errors.New("FileSystem.MaxMemoryUsage and FileSystem.MaxMemoryUsageMegabytes cannot both be set")
	case fileSystem.MaxMemoryUsage != "":
		err = usage.FromSandboxFilesystemMaxMemoryUsage0(fileSystem.MaxMemoryUsage)
	case fileSystem.MaxMemoryUsageMegabytes != 0:
		err = usage.FromSandboxFilesystemMaxMemoryUsage1(fileSystem.MaxMemoryUsageMegabytes)
	default:
		return &managementapi.SandboxFilesystem{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("encoding filesystem max memory usage: %w", err)
	}
	return &managementapi.SandboxFilesystem{MaxMemoryUsage: &usage}, nil
}

func fileSystemFromAPI(fileSystem *managementapi.SandboxFilesystem) (FileSystem, error) {
	if fileSystem.MaxMemoryUsage == nil {
		return FileSystem{}, nil
	}
	if usage, err := fileSystem.MaxMemoryUsage.AsSandboxFilesystemMaxMemoryUsage0(); err == nil {
		return FileSystem{MaxMemoryUsage: usage}, nil
	}
	megabytes, err := fileSystem.MaxMemoryUsage.AsSandboxFilesystemMaxMemoryUsage1()
	if err != nil {
		return FileSystem{}, fmt.Errorf("filesystem max memory usage is neither a string nor an integer: %w", err)
	}
	return FileSystem{MaxMemoryUsageMegabytes: megabytes}, nil
}

func volumeMountsToAPI(mounts []VolumeMount) *[]managementapi.SandboxVolumeAttachment {
	if mounts == nil {
		return nil
	}
	result := make([]managementapi.SandboxVolumeAttachment, 0, len(mounts))
	for _, mount := range mounts {
		result = append(result, managementapi.SandboxVolumeAttachment{
			Name:      mount.Name,
			MountPath: mount.MountPath,
			ReadOnly:  optional(mount.ReadOnly),
		})
	}
	return &result
}

func volumeMountsFromAPI(mounts []managementapi.SandboxVolumeAttachment) []VolumeMount {
	result := make([]VolumeMount, 0, len(mounts))
	for _, mount := range mounts {
		result = append(result, VolumeMount{
			Name:      mount.Name,
			MountPath: mount.MountPath,
			ReadOnly:  deref(mount.ReadOnly),
		})
	}
	return result
}

func networkToAPI(network *Network) *managementapi.SandboxNetwork {
	if network == nil {
		return nil
	}
	result := &managementapi.SandboxNetwork{}
	if network.Firewall != nil {
		var rulesets *[]managementapi.SandboxFirewallConfigRulesets
		if network.Firewall.Rulesets != nil {
			converted := make([]managementapi.SandboxFirewallConfigRulesets, 0, len(network.Firewall.Rulesets))
			for _, ruleset := range network.Firewall.Rulesets {
				converted = append(converted, managementapi.SandboxFirewallConfigRulesets(ruleset))
			}
			rulesets = &converted
		}
		result.Firewall = &managementapi.SandboxFirewallConfig{Rulesets: rulesets}
	}
	if proxy := network.Proxy; proxy != nil {
		result.Proxy = &managementapi.SandboxProxyConfig{
			AllowedDomains:   optionalSlice(proxy.AllowedDomains),
			ForbiddenDomains: optionalSlice(proxy.ForbiddenDomains),
			Bypass:           optionalSlice(proxy.Bypass),
		}
		if proxy.Routing != nil {
			routing := make([]managementapi.SandboxProxyTarget, 0, len(proxy.Routing))
			for _, rule := range proxy.Routing {
				routing = append(routing, managementapi.SandboxProxyTarget{
					Destinations: optionalSlice(rule.Destinations),
					Headers:      optionalMap(rule.Headers),
					Body:         optionalMap(rule.Body),
					Secrets:      optionalMap(rule.Secrets),
				})
			}
			result.Proxy.Routing = &routing
		}
	}
	return result
}

func networkFromAPI(network *managementapi.SandboxNetwork) *Network {
	if network == nil {
		return nil
	}
	result := &Network{}
	if network.Firewall != nil {
		result.Firewall = &NetworkFirewall{}
		for _, ruleset := range deref(network.Firewall.Rulesets) {
			result.Firewall.Rulesets = append(result.Firewall.Rulesets, NetworkFirewallRuleset(ruleset))
		}
	}
	if proxy := network.Proxy; proxy != nil {
		result.Proxy = &NetworkProxy{
			AllowedDomains:   deref(proxy.AllowedDomains),
			ForbiddenDomains: deref(proxy.ForbiddenDomains),
			Bypass:           deref(proxy.Bypass),
		}
		for _, rule := range deref(proxy.Routing) {
			result.Proxy.Routing = append(result.Proxy.Routing, NetworkProxyRoutingRule{
				Destinations: deref(rule.Destinations),
				Headers:      deref(rule.Headers),
				Body:         deref(rule.Body),
				Secrets:      deref(rule.Secrets),
			})
		}
	}
	return result
}

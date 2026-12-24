package sandbox

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/basetenlabs/baseten-go/client/sandboxapi"
)

// A field the server adds to a generated type but that no hand-written type
// carries is a silent omission. These tests make it a failing test instead:
// every pair's field names must match, case-insensitively since the generated
// names keep the wire's initialisms as written (ExternalId, Pid), after the
// listed renames, and every deliberately one-sided field is listed with its
// reason. Field types may differ; the conversions and their tests own those.
type parityPair struct {
	name      string
	ours      any
	generated any
	// renamed maps our field name to the generated one it converts to or
	// from.
	renamed map[string]string
	// oursOnly and generatedOnly name the deliberately one-sided fields, with
	// the reason.
	oursOnly      map[string]string
	generatedOnly map[string]string
}

func TestTypeParity(t *testing.T) {
	ttlPolicy := map[string]string{"After": "Value"}
	ttlOnly := map[string]string{"At": "the time of DATE policies"}
	for _, pair := range []parityPair{
		{name: "Info", ours: Info{}, generated: managementapi.Sandbox{}},
		{
			name: "EnvValue", ours: EnvValue{}, generated: managementapi.SandboxEnv{},
			renamed:       map[string]string{"NonSecret": "Secret"},
			generatedOnly: map[string]string{"Name": "the key of Info.Envs"},
		},
		{name: "Lifecycle", ours: Lifecycle{}, generated: managementapi.SandboxLifecycle{}},
		{
			name: "ExpirationPolicy/TTLIdle", ours: ExpirationPolicy{}, generated: managementapi.SandboxTTLIdleExpirationPolicy{},
			renamed: ttlPolicy, oursOnly: ttlOnly,
		},
		{
			name: "ExpirationPolicy/TTLMaxAge", ours: ExpirationPolicy{}, generated: managementapi.SandboxTTLMaxAgeExpirationPolicy{},
			renamed: ttlPolicy, oursOnly: ttlOnly,
		},
		{
			name: "ExpirationPolicy/Date", ours: ExpirationPolicy{}, generated: managementapi.SandboxDateExpirationPolicy{},
			renamed:  map[string]string{"At": "Value"},
			oursOnly: map[string]string{"After": "the duration of TTL policies"},
		},
		{name: "Port", ours: Port{}, generated: managementapi.SandboxPort{}},
		{
			name: "FileSystem", ours: FileSystem{}, generated: managementapi.SandboxFilesystem{},
			oursOnly: map[string]string{"MaxMemoryUsageMegabytes": "the integer form of MaxMemoryUsage"},
		},
		{name: "ProcessInfo", ours: ProcessInfo{}, generated: sandboxapi.ProcessResponse{}},
		{name: "ProcessLogs", ours: ProcessLogs{}, generated: sandboxapi.ProcessLogs{}},
		{name: "ProcessExecOptions", ours: ProcessExecOptions{}, generated: sandboxapi.ProcessRequest{}},
		{
			name: "ProcessExecStreamOptions", ours: ProcessExecStreamOptions{}, generated: sandboxapi.ProcessRequest{},
			generatedOnly: map[string]string{"WaitForCompletion": "always sent true, to stream"},
		},
		{name: "PreviewInfo", ours: PreviewInfo{}, generated: managementapi.SandboxPreview{}},
		{name: "PreviewTokenInfo", ours: PreviewTokenInfo{}, generated: managementapi.SandboxPreviewToken{}},
		{
			name: "ImageInfo", ours: ImageInfo{}, generated: managementapi.SandboxImage{},
			renamed: map[string]string{"SizeBytes": "Size"},
		},
		{
			name: "ImageTagInfo", ours: ImageTagInfo{}, generated: managementapi.SandboxImageTag{},
			renamed: map[string]string{"SizeBytes": "Size"},
		},
		{
			name: "ImageLogLine", ours: ImageLogLine{}, generated: managementapi.SandboxImageBuildLog{},
			renamed: map[string]string{"Text": "Message"},
		},
		{
			name: "ImageCleanupResult", ours: ImageCleanupResult{}, generated: managementapi.CleanupSandboxImagesResponse{},
			generatedOnly: map[string]string{
				"HasMore":   "Cleanup calls until none remain",
				"Remaining": "reported between calls in ImageCleanupProgress",
			},
		},
		{
			name: "ImageLibraryInfo", ours: ImageLibraryInfo{}, generated: managementapi.SandboxLibraryImage{},
			oursOnly: map[string]string{
				"CreationExtraArgs": "flattened from CreationOptions",
				"CreationVolumes":   "flattened from CreationOptions",
			},
			generatedOnly: map[string]string{
				"CreationOptions": "flattened into CreationExtraArgs and CreationVolumes",
				"Hidden":          "always false in listings",
				"ComingSoon":      "always false in listings",
			},
		},
		{name: "ImageLibraryVolume", ours: ImageLibraryVolume{}, generated: managementapi.SandboxLibraryImageVolume{}},
		{
			name: "VolumeInfo", ours: VolumeInfo{}, generated: managementapi.SandboxVolume{},
			oursOnly: map[string]string{"SizeMegabytes": "the integer form of Size"},
		},
		{name: "VolumeMount", ours: VolumeMount{}, generated: managementapi.SandboxVolumeAttachment{}},
		{name: "SnapshotInfo", ours: SnapshotInfo{}, generated: managementapi.SandboxSnapshot{}},
		{
			name: "ForkOptions/Sandbox", ours: ForkOptions{}, generated: managementapi.ForkSandboxRequest{},
			oursOnly: map[string]string{
				"SourceName": "a path parameter",
				"SnapshotID": "the path parameter of the snapshot fork",
			},
		},
		{
			name: "ForkOptions/Snapshot", ours: ForkOptions{}, generated: managementapi.ForkSandboxSnapshotRequest{},
			oursOnly: map[string]string{
				"SourceName": "the path parameter of the sandbox fork",
				"SnapshotID": "a path parameter",
			},
		},
		{
			name: "ScheduleInfo", ours: ScheduleInfo{}, generated: managementapi.SandboxSchedule{},
			oursOnly:      map[string]string{"Trigger": "carries Type and Value"},
			generatedOnly: map[string]string{"Type": "carried by Trigger", "Value": "carried by Trigger"},
		},
		{name: "ScheduleInput", ours: ScheduleInput{}, generated: managementapi.SandboxScheduleInput{}},
		{
			name: "ScheduleCreateOptions", ours: ScheduleCreateOptions{}, generated: managementapi.CreateSandboxScheduleRequest{},
			oursOnly:      map[string]string{"Trigger": "carries Type and Value"},
			generatedOnly: map[string]string{"Type": "carried by Trigger", "Value": "carried by Trigger"},
		},
		{
			name: "ScheduleUpdateOptions", ours: ScheduleUpdateOptions{}, generated: managementapi.UpdateSandboxScheduleRequest{},
			oursOnly: map[string]string{
				"ID":      "a path parameter",
				"Trigger": "carries Type and Value",
			},
			generatedOnly: map[string]string{"Type": "carried by Trigger", "Value": "carried by Trigger"},
		},
		{name: "ScheduleExecutionInfo", ours: ScheduleExecutionInfo{}, generated: managementapi.SandboxScheduleExecution{}},
		{
			name: "Network", ours: Network{}, generated: managementapi.SandboxNetwork{},
			generatedOnly: map[string]string{"Subnet": "always default; creation refuses any other value"},
		},
		{name: "NetworkFirewall", ours: NetworkFirewall{}, generated: managementapi.SandboxFirewallConfig{}},
		{name: "NetworkProxy", ours: NetworkProxy{}, generated: managementapi.SandboxProxyConfig{}},
		{name: "NetworkProxyRoutingRule", ours: NetworkProxyRoutingRule{}, generated: managementapi.SandboxProxyTarget{}},
		{
			name: "DriveMount/Info", ours: DriveMount{}, generated: sandboxapi.DriveMountInfo{},
			generatedOnly: map[string]string{
				"GidMap": "ownership remapping is not exposed",
				"UidMap": "ownership remapping is not exposed",
			},
		},
		{
			name: "DriveMount/Response", ours: DriveMount{}, generated: sandboxapi.DriveMountResponse{},
			generatedOnly: map[string]string{
				"GidMap":  "ownership remapping is not exposed",
				"UidMap":  "ownership remapping is not exposed",
				"Message": "reported in the error when Success is false",
				"Success": "false becomes an error",
			},
		},
	} {
		t.Run(pair.name, func(t *testing.T) {
			generated := map[string]bool{}
			for _, name := range exportedFields(pair.generated) {
				generated[strings.ToLower(name)] = true
			}
			ours := exportedFields(pair.ours)
			// Entries naming a field that no longer exists are stale.
			for name := range pair.oursOnly {
				if !slices.Contains(ours, name) {
					t.Errorf("ours-only field %s of %s is not in our type", name, pair.name)
				}
			}
			for name := range pair.renamed {
				if !slices.Contains(ours, name) {
					t.Errorf("renamed field %s of %s is not in our type", name, pair.name)
				}
			}
			for _, name := range ours {
				if _, ok := pair.oursOnly[name]; ok {
					continue
				}
				counterpart := name
				if renamed, ok := pair.renamed[name]; ok {
					counterpart = renamed
				}
				if !generated[strings.ToLower(counterpart)] {
					t.Errorf("%s.%s has no generated counterpart %s", pair.name, name, counterpart)
				}
				delete(generated, strings.ToLower(counterpart))
			}
			for name := range pair.generatedOnly {
				// Also fails when one of our fields already carries it.
				if !generated[strings.ToLower(name)] {
					t.Errorf("generated-only field %s of %s is not in the generated type, or is carried by ours", name, pair.name)
				}
				delete(generated, strings.ToLower(name))
			}
			for name := range generated {
				t.Errorf("generated field %q of %s is not carried by our type; add it or list it as generated-only", name, pair.name)
			}
		})
	}
}

// ImageLibraryInfo flattens the generated creation options into its own
// Creation fields, so a field added to them has no twin to compare against.
func TestImageLibraryCreationOptionsFlattened(t *testing.T) {
	fields := exportedFields(managementapi.SandboxLibraryImageCreationOptions{})
	if !slices.Equal(fields, []string{"ExtraArgs", "Volumes"}) {
		t.Errorf("generated creation options have fields %v; flatten the new ones into ImageLibraryInfo", fields)
	}
}

func exportedFields(value any) []string {
	var names []string
	for field := range reflect.TypeOf(value).Fields() {
		if field.IsExported() {
			names = append(names, field.Name)
		}
	}
	slices.Sort(names)
	return names
}

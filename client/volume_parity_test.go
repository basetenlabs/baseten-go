package client

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"testing"

	internal "github.com/basetenlabs/baseten-go/internal/volume"
	"github.com/basetenlabs/baseten-go/internal/volume/transfer"
)

// Translation layers rot by twin drift: a field added to an internal struct
// but not to its public twin is a silent omission — this repository has one
// on its own ledger, where the download result gained containment warnings
// internally and the public result went without them until the parity tests
// were built. These tests make a drifted twin a red test instead: every
// pair's field-name sets must match after applying the documented renames,
// and every deliberate one-sided field must be named in an exception list
// with its reason living here, next to the assertion that enforces it.
//
// Field TYPES may deliberately differ (the public string manifest digest vs
// the internal 32-byte digest; the Store interface vs the internal function
// pair); the boundary translation and its tests own those conversions. Names
// are what drift silently.
//
// The table itself is guarded by TestVolumeVocabularyIsClassified below:
// every exported type declared in the vocabulary files must appear either
// here or in that test's exception list, so a pair silently dropped from
// this table is a red test too — matching by name means a rename wave is
// exactly when a pair could otherwise vanish without a compile error.

type twinPair struct {
	name     string
	public   any
	internal any
	// renamed maps a public field name to the internal name it translates
	// to or from.
	renamed map[string]string
	// publicOnly names fields that deliberately exist only on the public
	// side, with the reason.
	publicOnly map[string]string
	// internalOnly names fields that deliberately exist only on the
	// internal side, with the reason.
	internalOnly map[string]string
}

// volumeTwinPairs is the pair table, shared by the drift test and the
// classification test.
func volumeTwinPairs() []twinPair {
	seamOnly := map[string]string{
		"Store": "the public seam is one VolumeObjectStore interface; internally it is the DownloadObject and Decompress function pair",
	}
	const tokenOnly = "the hosting chooses which capability token the exchange mints; the engine is handed the token"
	seamInternal := map[string]string{
		"DownloadObject": "half of the public Store interface",
		"Decompress":     "half of the public Store interface",
		"Limiter": "internal mechanics, never public: the Limiter/Permit/Outcome seam changed semantics twice in one review cycle " +
			"(the untimed zero-routing, then the coarse-clock meaning of a zero duration); public, both would have been API breaks",
	}
	return []twinPair{
		{name: "VolumeConcurrencyOptions", public: VolumeConcurrencyOptions{}, internal: internal.Concurrency{}},
		{name: "VolumeProgress", public: VolumeProgress{}, internal: internal.Progress{}},
		{name: "VolumeObjectCredentials", public: VolumeObjectCredentials{}, internal: internal.Credentials{}},
		{name: "VolumeObjectDownload", public: VolumeObjectDownload{}, internal: internal.ObjectDownload{}},
		{name: "VolumeObjectResult", public: VolumeObjectResult{}, internal: internal.ObjectResult{}},
		{name: "VolumeWarning", public: VolumeWarning{}, internal: internal.ContainmentWarning{}},
		{
			name: "VolumeEntry", public: VolumeEntry{}, internal: internal.Entry{},
			// Both renames say the same thing: the public name is what a Go
			// caller expects, the internal one is what the wire calls it.
			renamed: map[string]string{"ModTime": "MTime", "LinkTarget": "Target"},
		},
		// Both results name the version they settled on. Publicly that is a
		// ref pinned to the digest, since a ref is what a caller quotes back;
		// internally it is the digest alone, because rendering a ref is the
		// boundary's job and the engine never needed the rendered form.
		{
			name: "PushVolumeResult", public: PushVolumeResult{}, internal: transfer.PushResult{},
			renamed: map[string]string{"VersionRef": "ManifestDigest"},
		},
		{
			name: "PullVolumeResult", public: PullVolumeResult{}, internal: transfer.PullResult{},
			renamed: map[string]string{"VersionRef": "ManifestDigest"},
		},
		{
			name: "VolumeManifest", public: VolumeManifest{}, internal: transfer.ManifestResult{},
			// Entries are the flattened public form of the internal manifest's
			// three per-record-type slices, which is what volume.Entry is for.
			renamed: map[string]string{"VersionRef": "ManifestDigest", "Entries": "Manifest"},
		},
		{
			name: "FetchVolumeManifestOptions", public: FetchVolumeManifestOptions{}, internal: transfer.ManifestOptions{},
			renamed:      map[string]string{"Hasher": "NewHasher"},
			publicOnly:   map[string]string{"Store": seamOnly["Store"], "Hosting": tokenOnly},
			internalOnly: seamInternal,
		},
		{
			name: "PushVolumeOptions", public: PushVolumeOptions{}, internal: transfer.PushOptions{},
			renamed: map[string]string{"Hasher": "NewHasher"},
			publicOnly: map[string]string{
				"Store":   seamOnly["Store"],
				"Hosting": tokenOnly,
				"Ref": "a push names its volume with one VolumeRef; the engine is handed the two parts it needs, " +
					"since it never sees a selector or a path and a ref it cannot fully honour would invite one",
			},
			internalOnly: map[string]string{
				"DownloadObject": seamInternal["DownloadObject"],
				"Decompress":     seamInternal["Decompress"],
				"Limiter":        seamInternal["Limiter"],
				"Namespace":      "the namespace of the public Ref, folded to lowercase in the translation",
				"Volume":         "the volume of the public Ref, folded to lowercase in the translation",
			},
		},
		{
			name: "PullVolumeOptions", public: PullVolumeOptions{}, internal: transfer.PullOptions{},
			// StripRefPath is a flag publicly and the path it resolves to
			// internally, because the only prefix worth standing for is the
			// one the ref already named: a second spelling of it could
			// disagree with the first.
			renamed:      map[string]string{"Hasher": "NewHasher", "StripRefPath": "StripPrefix"},
			publicOnly:   map[string]string{"Store": seamOnly["Store"], "Hosting": tokenOnly},
			internalOnly: seamInternal,
		},
	}
}

func TestPublicTwinsDoNotDrift(t *testing.T) {
	for _, pair := range volumeTwinPairs() {
		t.Run(pair.name, func(t *testing.T) {
			pub := fieldNames(reflect.TypeOf(pair.public))
			internalNames := fieldNames(reflect.TypeOf(pair.internal))

			mapped := map[string]bool{}
			for name := range pub {
				if reason, ok := pair.publicOnly[name]; ok {
					_ = reason
					continue
				}
				want := name
				if r, ok := pair.renamed[name]; ok {
					want = r
				}
				if !internalNames[want] {
					t.Errorf("public field %s has no internal twin %q — either the internal side lost it or the exception list is missing an entry", name, want)
				}
				mapped[want] = true
			}
			for name := range internalNames {
				if mapped[name] {
					continue
				}
				if _, ok := pair.internalOnly[name]; ok {
					continue
				}
				t.Errorf("internal field %s has no public twin — a caller-visible capability drifted, or the exception list is missing an entry", name)
			}
		})
	}
}

// TestVolumeVocabularyIsClassified is the exhaustiveness leg: every exported
// type declared in the volume vocabulary files must be a pair in the twin
// table or carry a reasoned entry here. Without it, deleting a row from the
// table — both types intact — would silently stop checking that pair; the
// pairs are matched by name, so a rename wave is the exact moment that could
// happen.
func TestVolumeVocabularyIsClassified(t *testing.T) {
	// Types with no struct twin to compare fields against, each with the
	// reason it is not in the table.
	exceptions := map[string]string{
		"VolumePhase":         "defined string type; its values mirror the internal phase strings and cross the boundary as a cast — VolumeProgress's parity covers the field that carries it",
		"VolumeWarningKind":   "defined uint8 type crossing the boundary as a positional cast; TestVolumeWarningKindCastIsValueExact guards the mirror value by value with a count leg, and VolumeWarning's parity covers the field that carries it",
		"VolumeErrorReason":   "defined string type mirroring the service's wire reason strings, so a reason the service adds flows through without new API",
		"VolumeHosting":       "defined string type with no engine counterpart: it chooses the token exchange's hosting, and apiHosting's switch translates it to the management API's value, which TestVolumeHostingTranslation pins",
		"VolumeTokenScope":    "defined string type with no engine counterpart: it names what the token exchange is asked for, and is cast to the management API's scope",
		"VolumeTokenProvider": "the token seam interface; the engine is handed a bdn.TokenSource built over it by volumeTokenSource",
		"VolumeTokenOptions":  "what a token provider is asked for; the engine never sees it, only the token that comes back",
		"VolumeToken":         "what a token provider returns; the engine's bdn.TokenSource takes its Token and Endpoint as plain strings",
		"VolumeError":         "deliberately narrower than the internal error: Reason and Message are the caller's API, Err wraps the whole original chain, and the internal Code and Domain stay internal — volumeOpError owns the translation",
		"VolumeObjectStore":   "the seam interface; its two halves are the internal DownloadObject and Decompress function pair, excepted per pair in the table",
		"VolumeEntryKind":     "defined string type; volume.EntryKind is a uint8 iota, so the two are related by volumeEntryKind's switch rather than by fields, and VolumeEntry's parity covers the field that carries it",
		"VolumePulledEntry":   "embeds VolumeEntry and adds the Reader; internally the two are the handler's separate entry and io.Reader parameters, so there is no struct to compare against",
		"VolumeRefLevel":      "defined int type derived from which of VolumeRef's fields are set, with no internal counterpart at all: the engine is handed a namespace and a volume and never reasons about ref levels",
		"VolumeRef":           "no internal twin by design. bdn.ResolveRequest is the nearest thing and is deliberately narrower (no path, no level, no validation) because a ref's grammar belongs on the public side and the engine only ever needs what it sends",
	}

	inTable := map[string]bool{}
	for _, pair := range volumeTwinPairs() {
		inTable[pair.name] = true
	}

	declared := exportedTypeDecls(t, "management_volume.go", "volume_ref.go", "volume_entry.go")
	if len(declared) == 0 {
		t.Fatal("no exported types found in the vocabulary files — the enumeration is broken, not the vocabulary empty")
	}
	for _, name := range declared {
		if inTable[name] {
			continue
		}
		if _, ok := exceptions[name]; ok {
			continue
		}
		t.Errorf("exported type %s is neither a pair in the twin table nor in the exception list — classify it", name)
	}
	for name := range exceptions {
		if inTable[name] {
			t.Errorf("%s is both a pair and an exception — one entry must go", name)
		}
	}
}

// exportedTypeDecls parses the named files of this package and returns the
// exported type names they declare.
func exportedTypeDecls(t *testing.T, files ...string) []string {
	t.Helper()
	var names []string
	fset := token.NewFileSet()
	for _, file := range files {
		parsed, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts := spec.(*ast.TypeSpec)
				if ts.Name.IsExported() {
					names = append(names, ts.Name.Name)
				}
			}
		}
	}
	return names
}

func fieldNames(t reflect.Type) map[string]bool {
	names := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		names[t.Field(i).Name] = true
	}
	return names
}

// TestVolumeWarningKindCastIsValueExact guards the one positional cast at the
// boundary: VolumeWarningKind and the internal containment kind are both
// iota-defined, and the download translation maps them by VALUE. The two
// const blocks are independent declarations — swapping two kinds on one
// side, or appending to one side only, changes no type and fails no compile,
// and every suite stays green while a caller branches on the wrong kind. So
// the mirror is asserted here value by value, with a declared-count leg that
// forces a kind added to either enum into this table.
func TestVolumeWarningKindCastIsValueExact(t *testing.T) {
	pairs := []struct {
		name     string
		public   VolumeWarningKind
		internal internal.ContainmentWarningKind
	}{
		{"DanglingLink", VolumeWarningKindDanglingLink, internal.WarningDanglingLink},
		{"LinkThroughFile", VolumeWarningKindLinkThroughFile, internal.WarningLinkThroughFile},
		{"ParentUnrecorded", VolumeWarningKindParentUnrecorded, internal.WarningParentUnrecorded},
		{"PathNormalized", VolumeWarningKindPathNormalized, internal.WarningPathNormalized},
	}
	for _, p := range pairs {
		if uint8(p.public) != uint8(p.internal) {
			t.Errorf("%s: the boundary cast delivers the wrong kind — public value %d, internal value %d",
				p.name, uint8(p.public), uint8(p.internal))
		}
	}

	publicCount := declaredConstCount(t, "management_volume.go", "VolumeWarningKind")
	internalCount := declaredConstCount(t, filepath.Join("..", "internal", "volume", "containment.go"), "ContainmentWarningKind")
	if publicCount == 0 || internalCount == 0 {
		t.Fatalf("enumeration found %d public and %d internal declared kinds — the guard is measuring nothing", publicCount, internalCount)
	}
	if publicCount != len(pairs) || internalCount != len(pairs) {
		t.Errorf("declared kinds: %d public, %d internal, %d paired here — every kind on either side must be in the table",
			publicCount, internalCount, len(pairs))
	}
}

// declaredConstCount parses file and counts the constants declared with (or
// inheriting, within an iota block) the named type.
func declaredConstCount(t *testing.T, file, typeName string) int {
	t.Helper()
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, decl := range parsed.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		inBlock := false
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			if vs.Type != nil {
				id, isIdent := vs.Type.(*ast.Ident)
				inBlock = isIdent && id.Name == typeName
			}
			if inBlock {
				count += len(vs.Names)
			}
		}
	}
	return count
}

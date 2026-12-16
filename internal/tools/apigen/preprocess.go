package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// preprocessedSpec is the result of preprocessSpec: the transformed JSON
// bytes plus a sidecar `discriminator.mapping` table keyed by Go schema name
// (post V1 stripping). oapi-codegen ignores discriminator mappings, so
// postProcess restores wire values from this table. A schema maps to more than
// one value when the mapping selects it for several payload values.
type preprocessedSpec struct {
	data                []byte
	discriminatorValues map[string][]string
	// discriminatorRequired is keyed by Go schema name (post V1 rename) and
	// is true when the union member requires its discriminator property.
	// oapi-codegen then emits that field as a non-pointer string, so
	// postProcess must assign the wire literal directly instead of taking its
	// address.
	discriminatorRequired map[string]bool
	// nullDistinct maps a Go schema name (post V1 rename) to the Go field
	// names on it that the spec marks `x-null-distinct`. postProcess retypes
	// those fields to Optional[T] so callers can send an explicit null.
	nullDistinct map[string][]string
	// securitySchemes lists the spec's `components.securitySchemes` keys.
	// oapi-codegen emits a scopes constant and a context-key type per scheme,
	// which only server code uses; postProcess deletes them.
	securitySchemes []string
}

// nullDistinctExtension marks a property whose explicit null differs from its
// omission. Emitted by the Django REST layer's NULL_DISTINCT; see the comment
// on that constant for when it applies.
const nullDistinctExtension = "x-null-distinct"

// preprocessSpec transforms an OpenAPI 3.1 spec to 3.0-compatible form so
// that oapi-codegen can process it, and cleans up schema names.
func preprocessSpec(data []byte) (*preprocessedSpec, error) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parsing spec JSON: %w", err)
	}

	if v, ok := doc["openapi"].(string); ok && strings.HasPrefix(v, "3.1") {
		doc["openapi"] = "3.0.3"
	}

	if err := inlineComponentParameters(doc); err != nil {
		return nil, err
	}
	removeHeaderParameters(doc)
	if err := injectResponseSchemas(doc); err != nil {
		return nil, err
	}

	// Build the schema rename map from schema names before walking.
	schemaRenames, err := buildSchemaRenames(doc)
	if err != nil {
		return nil, err
	}

	discriminatorValues := map[string][]string{}
	if err := preprocessNode(doc, schemaRenames, discriminatorValues); err != nil {
		return nil, err
	}
	// Mapping keys arrive in Go map order, so sort for stable generated output.
	for _, values := range discriminatorValues {
		slices.Sort(values)
	}

	// Harvest discriminator required-ness before the schema keys are renamed,
	// so member $refs still resolve against the original schema names.
	discriminatorRequired := harvestDiscriminatorRequired(doc, schemaRenames)

	nullDistinct := harvestNullDistinct(doc, schemaRenames)

	// Rename the schema keys themselves.
	if schemas := componentSchemas(doc); schemas != nil {
		for old, renamed := range schemaRenames {
			schemas[renamed] = schemas[old]
			delete(schemas, old)
		}
	}

	pruneUnusedComponents(doc)

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshaling converted spec: %w", err)
	}
	return &preprocessedSpec{
		data:                  out,
		discriminatorValues:   discriminatorValues,
		discriminatorRequired: discriminatorRequired,
		nullDistinct:          nullDistinct,
		securitySchemes:       harvestSecuritySchemes(doc),
	}, nil
}

// intentionalOrphanExtension marks a component schema that no operation
// references on purpose, such as the body of a webhook the API sends rather
// than receives. It is generated all the same.
const intentionalOrphanExtension = "x-intentional-orphan"

// pruneUnusedComponents removes the components nothing references, as
// oapi-codegen's own pruning would (which the configs turn off with
// skip-prune), except schemas marked x-intentional-orphan. Like oapi-codegen,
// it repeats until a pass removes nothing, counting references from paths and
// from the components still in place, and never removes security schemes.
func pruneUnusedComponents(doc map[string]any) {
	components, _ := doc["components"].(map[string]any)
	for {
		refs := map[string]bool{}
		collectRefs(doc["paths"], refs)
		collectRefs(components, refs)
		removed := false
		for section, entries := range components {
			if section == "securitySchemes" {
				continue
			}
			entryMap, _ := entries.(map[string]any)
			for name, entry := range entryMap {
				if refs["#/components/"+section+"/"+name] {
					continue
				}
				if schema, _ := entry.(map[string]any); section == "schemas" && schema[intentionalOrphanExtension] == true {
					continue
				}
				delete(entryMap, name)
				removed = true
			}
		}
		if !removed {
			return
		}
	}
}

// collectRefs adds every $ref value found under node to refs.
func collectRefs(node any, refs map[string]bool) {
	switch v := node.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			refs[ref] = true
		}
		for _, child := range v {
			collectRefs(child, refs)
		}
	case []any:
		for _, child := range v {
			collectRefs(child, refs)
		}
	}
}

// harvestSecuritySchemes returns the spec's security scheme names, sorted for
// stable output.
func harvestSecuritySchemes(doc map[string]any) []string {
	components, ok := doc["components"].(map[string]any)
	if !ok {
		return nil
	}
	schemes, ok := components["securitySchemes"].(map[string]any)
	if !ok {
		return nil
	}
	return slices.Sorted(maps.Keys(schemes))
}

// harvestNullDistinct records which properties carry the x-null-distinct
// extension, keyed by Go schema name (post V1 rename) with Go field names as
// values. oapi-codegen drops unknown extensions and renders every optional
// property as a pointer with omitempty, which cannot encode an explicit null,
// so postProcess retypes these fields afterwards.
//
// Only properties of named component schemas are read, since a Go field can
// only be located by its containing type name.
func harvestNullDistinct(doc map[string]any, schemaRenames map[string]string) map[string][]string {
	marked := map[string][]string{}
	schemas := componentSchemas(doc)
	for schemaName, schema := range schemas {
		schemaMap, _ := schema.(map[string]any)
		props, _ := schemaMap["properties"].(map[string]any)
		for propName, prop := range props {
			propMap, _ := prop.(map[string]any)
			if flag, _ := propMap[nullDistinctExtension].(bool); !flag {
				continue
			}
			goName := schemaName
			if renamed, ok := schemaRenames[schemaName]; ok {
				goName = renamed
			}
			marked[goName] = append(marked[goName], propertyGoFieldName(propName))
		}
	}
	for _, fields := range marked {
		slices.Sort(fields)
	}
	return marked
}

// propertyGoFieldName converts a JSON property name to the exported Go field
// name oapi-codegen generates for it (min_replica becomes MinReplica).
func propertyGoFieldName(prop string) string {
	var b strings.Builder
	newWord := true
	for _, r := range prop {
		if r == '_' || r == '-' || r == '.' || r == ' ' {
			newWord = true
			continue
		}
		if newWord {
			b.WriteString(strings.ToUpper(string(r)))
			newWord = false
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// harvestDiscriminatorRequired records, for each discriminated-union member
// schema, whether the member requires the union's discriminator property.
// Results are keyed by Go schema name (post V1 rename) to match the From{Name}
// methods postProcess rewrites. Must run before schema keys are renamed so the
// mapping $refs still resolve against the original names. Discriminators can be
// nested anywhere in the doc (e.g. on a property schema), so this walks the
// whole tree while resolving members against the top-level schema map.
func harvestDiscriminatorRequired(doc map[string]any, schemaRenames map[string]string) map[string]bool {
	required := map[string]bool{}
	schemas := componentSchemas(doc)
	if schemas == nil {
		return required
	}
	var walk func(node any)
	walk = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			harvestDiscriminatorNode(v, schemas, schemaRenames, required)
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(doc)
	return required
}

// harvestDiscriminatorNode records member required-ness for a single schema
// node that carries a discriminator with an explicit mapping.
func harvestDiscriminatorNode(schema, schemas map[string]any, schemaRenames map[string]string, required map[string]bool) {
	d, ok := schema["discriminator"].(map[string]any)
	if !ok {
		return
	}
	propName, _ := d["propertyName"].(string)
	mapping, ok := d["mapping"].(map[string]any)
	if propName == "" || !ok {
		return
	}
	const prefix = "#/components/schemas/"
	for _, refAny := range mapping {
		ref, _ := refAny.(string)
		memberName, ok := strings.CutPrefix(ref, prefix)
		if !ok {
			continue
		}
		member, ok := schemas[memberName].(map[string]any)
		if !ok {
			continue
		}
		goName := memberName
		if renamed, ok := schemaRenames[memberName]; ok {
			goName = renamed
		}
		required[goName] = propertyRequired(member, propName)
	}
}

func propertyRequired(schema map[string]any, prop string) bool {
	req, ok := schema["required"].([]any)
	if !ok {
		return false
	}
	for _, r := range req {
		if s, _ := r.(string); s == prop {
			return true
		}
	}
	return false
}

// inlineComponentParameters replaces every `$ref` to components/parameters
// with a copy of the parameter it names and drops the section. oapi-codegen
// emits a Go type alias per component parameter, named after the parameter, and
// clientgen resolves parameters itself so those aliases are never used. They
// also collide with schema type names (a `volume` parameter against the
// `VolumeV1` schema), which oapi-codegen reports as an unrecoverable duplicate.
func inlineComponentParameters(doc map[string]any) error {
	components, _ := doc["components"].(map[string]any)
	params, _ := components["parameters"].(map[string]any)
	if len(params) == 0 {
		return nil
	}
	paths, _ := doc["paths"].(map[string]any)
	for path, item := range paths {
		itemMap, _ := item.(map[string]any)
		// Parameters are declared on the path item itself and on each operation.
		for key, node := range itemMap {
			target := itemMap
			if key != "parameters" {
				opMap, _ := node.(map[string]any)
				if opMap == nil {
					continue
				}
				target = opMap
			}
			list, _ := target["parameters"].([]any)
			for i, entry := range list {
				entryMap, _ := entry.(map[string]any)
				ref, _ := entryMap["$ref"].(string)
				name, ok := strings.CutPrefix(ref, "#/components/parameters/")
				if !ok {
					continue
				}
				param, ok := params[name]
				if !ok {
					return fmt.Errorf("%s references unknown parameter %q", path, name)
				}
				// Copy, since one parameter is referenced by many paths and the
				// later walk mutates parameter schemas in place.
				cloned, err := clone(param)
				if err != nil {
					return fmt.Errorf("copying parameter %q: %w", name, err)
				}
				list[i] = cloned
			}
		}
	}
	delete(components, "parameters")
	return nil
}

// removeHeaderParameters drops `in: header` parameters from the path items and
// operations. oapi-codegen would otherwise add them to the operation's Params
// struct, where encodeQuery skips them since they carry no form tag, leaving
// fields that are silently never sent. Header values are set through
// [Client.Headers] instead. Must run after inlineComponentParameters so
// referenced parameters can be told apart by location.
func removeHeaderParameters(doc map[string]any) {
	paths, _ := doc["paths"].(map[string]any)
	for _, item := range paths {
		itemMap, _ := item.(map[string]any)
		for key, node := range itemMap {
			target := itemMap
			if key != "parameters" {
				opMap, _ := node.(map[string]any)
				if opMap == nil {
					continue
				}
				target = opMap
			}
			list, ok := target["parameters"].([]any)
			if !ok {
				continue
			}
			kept := slices.DeleteFunc(list, func(entry any) bool {
				entryMap, _ := entry.(map[string]any)
				return entryMap["in"] == "header"
			})
			if len(kept) == 0 {
				delete(target, "parameters")
			} else {
				target["parameters"] = kept
			}
		}
	}
}

// injectResponseSchemas hoists inline 2xx `application/json` response schemas
// into components/schemas so oapi-codegen emits a named type the client can
// return. Responses that are already a $ref are left alone. The schema name
// matches the client method name (e.g. GetProcess becomes GetProcessResponse).
//
// Without this, an operation whose success response is an inline oneOf, array,
// or free-form object has no resolvable type name and the client would fall
// back to discarding the body.
func injectResponseSchemas(doc map[string]any) error {
	components, _ := doc["components"].(map[string]any)
	if components == nil {
		components = map[string]any{}
		doc["components"] = components
	}
	schemas, _ := components["schemas"].(map[string]any)
	if schemas == nil {
		schemas = map[string]any{}
		components["schemas"] = schemas
	}
	names := resolveMethodNames(doc)
	paths, _ := doc["paths"].(map[string]any)
	for path, item := range paths {
		itemMap, _ := item.(map[string]any)
		for httpMethod, node := range itemMap {
			op, _ := node.(map[string]any)
			if httpMethod == "parameters" || op == nil {
				continue
			}
			responses, _ := op["responses"].(map[string]any)
			successCodes := successStatusCodes(op)
			for _, code := range successCodes {
				response, _ := responses[strconv.Itoa(code)].(map[string]any)
				content, _ := response["content"].(map[string]any)
				jsonContent, _ := content["application/json"].(map[string]any)
				schema, _ := jsonContent["schema"].(map[string]any)
				if schema == nil {
					continue
				}
				if _, isRef := schema["$ref"]; isRef {
					continue
				}
				// Only the first success code gets the bare name, so an operation
				// with several 2xx bodies yields one schema per code rather than
				// colliding.
				schemaName := names[methodKey(httpMethod, path)] + "Response"
				if code != successCodes[0] {
					schemaName += strconv.Itoa(code)
				}
				if _, exists := schemas[schemaName]; exists {
					return fmt.Errorf("injected response schema %s collides with an existing schema name", schemaName)
				}
				schemas[schemaName] = schema
				jsonContent["schema"] = map[string]any{"$ref": "#/components/schemas/" + schemaName}
			}
		}
	}
	return nil
}

func clone(node any) (any, error) {
	data, err := json.Marshal(node)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func componentSchemas(doc map[string]any) map[string]any {
	components, _ := doc["components"].(map[string]any)
	if components == nil {
		return nil
	}
	schemas, _ := components["schemas"].(map[string]any)
	return schemas
}

// buildSchemaRenames returns a map from old schema name to new name. A
// trailing "V1" is dropped for cleaner Go type names (e.g. "Model" instead of
// "ModelV1"), and a name that is not a valid Go identifier is folded into
// PascalCase (archive.Change becomes ArchiveChange) so clientgen can refer to
// it by the same name oapi-codegen emits.
func buildSchemaRenames(doc map[string]any) (map[string]string, error) {
	schemas := componentSchemas(doc)
	if schemas == nil {
		return nil, nil
	}
	renames := map[string]string{}
	for name := range schemas {
		renamed := strings.TrimSuffix(name, "V1")
		if !goIdentifierRe.MatchString(renamed) {
			renamed = toPascalCase(renamed)
		}
		if renamed != name {
			renames[name] = renamed
		}
	}
	taken := map[string]bool{}
	for name := range schemas {
		if _, ok := renames[name]; !ok {
			taken[name] = true
		}
	}
	for _, from := range slices.Sorted(maps.Keys(renames)) {
		to := renames[from]
		if taken[to] {
			return nil, fmt.Errorf("schema rename %s -> %s collides with an existing schema name", from, to)
		}
		taken[to] = true
	}
	return renames, nil
}

var goIdentifierRe = regexp.MustCompile(`^[A-Za-z_]\w*$`)

func preprocessNode(node any, schemaRenames map[string]string, discriminatorValues map[string][]string) error {
	switch v := node.(type) {
	case map[string]any:
		if err := preprocessSchema(v, schemaRenames, discriminatorValues); err != nil {
			return err
		}
		for _, child := range v {
			if err := preprocessNode(child, schemaRenames, discriminatorValues); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := preprocessNode(child, schemaRenames, discriminatorValues); err != nil {
				return err
			}
		}
	}
	return nil
}

// preprocessSchema handles nullable patterns and $ref renames in a single
// schema object, and harvests `discriminator.mapping` entries.
func preprocessSchema(schema map[string]any, schemaRenames map[string]string, discriminatorValues map[string][]string) error {
	// oapi-codegen uses an x-go-type name in place of generating the type.
	// The vendored sandboxes spec carries Blaxel's own Go type names, which
	// do not exist here.
	delete(schema, "x-go-type")

	// Convert type arrays: {"type": ["string", "null"]} -> {"type": "string", "nullable": true}
	if t, ok := schema["type"]; ok {
		if arr, ok := t.([]any); ok {
			var nonNull []string
			hasNull := false
			for _, item := range arr {
				if s, ok := item.(string); ok {
					if s == "null" {
						hasNull = true
					} else {
						nonNull = append(nonNull, s)
					}
				}
			}
			if hasNull {
				schema["nullable"] = true
			}
			if len(nonNull) == 1 {
				schema["type"] = nonNull[0]
			} else if len(nonNull) == 0 {
				delete(schema, "type")
			}
		}
	}

	// Convert anyOf with null: {"anyOf": [<schema>, {"type": "null"}]} ->
	// <schema> inlined with "nullable": true
	if anyOf, ok := schema["anyOf"].([]any); ok {
		var nonNull []any
		hasNull := false
		for _, item := range anyOf {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["type"].(string); ok && t == "null" && len(m) == 1 {
					hasNull = true
					continue
				}
			}
			nonNull = append(nonNull, item)
		}
		if hasNull && len(nonNull) == 1 {
			// Inline the single remaining schema and mark nullable
			if remaining, ok := nonNull[0].(map[string]any); ok {
				delete(schema, "anyOf")
				if _, isRef := remaining["$ref"]; isRef && len(remaining) == 1 {
					// A bare $ref can't take the nullable flag as a sibling:
					// OpenAPI 3.0 ignores every keyword next to a $ref, so
					// kin-openapi resolves the target and drops "nullable",
					// and oapi-codegen then emits a required field as a value
					// rather than a pointer, which can't represent null. Wrap
					// the ref in a single-element allOf so nullable lands on a
					// schema object that survives parsing. This also keeps the
					// property's own description instead of letting the
					// referenced type's description overwrite it.
					schema["allOf"] = []any{remaining}
				} else {
					maps.Copy(schema, remaining)
				}
				schema["nullable"] = true
			}
		} else if hasNull {
			schema["anyOf"] = nonNull
			schema["nullable"] = true
		}
	}

	// OpenAPI 3.1 encodes exclusive bounds as numbers
	// ({"exclusiveMinimum": 0}); 3.0 expects a paired number + boolean
	// ({"minimum": 0, "exclusiveMinimum": true}). Rewrite so the
	// downgraded spec parses under the 3.0 schema kin-openapi uses. This
	// runs after the anyOf inlining above, which can copy a numeric
	// exclusive bound up from a collapsed anyOf branch onto this schema.
	rewriteExclusiveBound(schema, "exclusiveMinimum", "minimum")
	rewriteExclusiveBound(schema, "exclusiveMaximum", "maximum")

	// Rewrite $ref strings to strip V1 suffixes. This runs last because
	// anyOf inlining above can introduce a $ref onto this schema.
	if ref, ok := schema["$ref"].(string); ok {
		const prefix = "#/components/schemas/"
		if after, ok := strings.CutPrefix(ref, prefix); ok {
			if newName, ok := schemaRenames[after]; ok {
				schema["$ref"] = prefix + newName
			}
		}
	}

	// Harvest `discriminator.mapping` keyed by Go schema name (post V1
	// stripping), so postProcess can put wire values back where
	// oapi-codegen dropped them. A mapping need not be injective: several
	// payload values may select the same member schema, which is how a member
	// whose discriminator property is a multi-value enum is encoded.
	if d, ok := schema["discriminator"].(map[string]any); ok {
		if m, ok := d["mapping"].(map[string]any); ok {
			const prefix = "#/components/schemas/"
			for key, refAny := range m {
				ref, _ := refAny.(string)
				name, ok := strings.CutPrefix(ref, prefix)
				if !ok {
					continue
				}
				if renamed, ok := schemaRenames[name]; ok {
					name = renamed
				}
				if !slices.Contains(discriminatorValues[name], key) {
					discriminatorValues[name] = append(discriminatorValues[name], key)
				}
			}
		}
	}
	return nil
}

func rewriteExclusiveBound(schema map[string]any, exclusiveKey, boundKey string) {
	v, ok := schema[exclusiveKey]
	if !ok {
		return
	}
	if _, isBool := v.(bool); isBool {
		return
	}
	switch n := v.(type) {
	case float64:
		schema[boundKey] = n
	case json.Number:
		schema[boundKey] = n
	default:
		return
	}
	schema[exclusiveKey] = true
}

// preprocessConfigSchema transforms the truss config JSON Schema for
// go-jsonschema:
//
//  1. Renames Truss*-prefixed $defs to Model* (keys, $refs, root title).
//  2. Collapses anyOf [T, {type:null}] -> T, and type:["X","null"] -> type:"X".
//     go-jsonschema doesn't model nullability cleanly; the truss schema has
//     zero required+nullable fields, so the null branch carries no information
//     beyond what Go's pointer/omitempty already expresses for optional
//     fields. We assert that invariant first.
//  3. Collapses anyOf whose branches have different types to a type list.
//     go-jsonschema merges anyOf branches into one schema, which keeps only one
//     branch's type, but renders a type list as interface{}.
func preprocessConfigSchema(data []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parsing config schema JSON: %w", err)
	}
	if err := assertNoRequiredNullable(doc, ""); err != nil {
		return nil, err
	}

	renames := buildConfigSchemaRenames(doc)
	renameConfigSchemaRefs(doc, renames)
	if defs := configSchemaDefs(doc); defs != nil {
		for old, renamed := range renames {
			if _, hasOld := defs[old]; hasOld {
				defs[renamed] = defs[old]
				delete(defs, old)
			}
		}
	}
	collapseNullables(doc)
	collapseMixedTypeUnions(doc)

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshaling config schema: %w", err)
	}
	return out, nil
}

func configSchemaDefs(doc map[string]any) map[string]any {
	defs, _ := doc["$defs"].(map[string]any)
	return defs
}

func buildConfigSchemaRenames(doc map[string]any) map[string]string {
	renames := map[string]string{}
	if defs := configSchemaDefs(doc); defs != nil {
		for name := range defs {
			if after, ok := strings.CutPrefix(name, "Truss"); ok {
				renames[name] = "Model" + after
			}
		}
	}
	if title, ok := doc["title"].(string); ok {
		if after, ok := strings.CutPrefix(title, "Truss"); ok {
			renames[title] = "Model" + after
		}
	}
	return renames
}

func renameConfigSchemaRefs(node any, renames map[string]string) {
	switch v := node.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			const prefix = "#/$defs/"
			if after, ok := strings.CutPrefix(ref, prefix); ok {
				if renamed, ok := renames[after]; ok {
					v["$ref"] = prefix + renamed
				}
			}
		}
		// go-jsonschema with --struct-name-from-title uses nested `title`
		// fields as struct names, so we also rename Truss-prefixed titles
		// inside $defs (which mirror their parent key).
		if title, ok := v["title"].(string); ok {
			if renamed, ok := renames[title]; ok {
				v["title"] = renamed
			}
		}
		for _, child := range v {
			renameConfigSchemaRefs(child, renames)
		}
	case []any:
		for _, child := range v {
			renameConfigSchemaRefs(child, renames)
		}
	}
}

// assertNoRequiredNullable errors if any required property has a nullable
// shape. The collapse below would silently lose null semantics for required
// fields, since Go's pointer/omitempty would no longer be available.
func assertNoRequiredNullable(node any, path string) error {
	switch v := node.(type) {
	case map[string]any:
		if props, ok := v["properties"].(map[string]any); ok {
			if req, ok := v["required"].([]any); ok {
				for _, r := range req {
					name, _ := r.(string)
					prop, _ := props[name].(map[string]any)
					if prop != nil && propIsNullable(prop) {
						return fmt.Errorf("required+nullable property at %s.%s: preprocess would lose null semantics", path, name)
					}
				}
			}
		}
		for k, child := range v {
			if err := assertNoRequiredNullable(child, path+"."+k); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range v {
			if err := assertNoRequiredNullable(child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func propIsNullable(prop map[string]any) bool {
	if anyOf, ok := prop["anyOf"].([]any); ok {
		for _, item := range anyOf {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["type"].(string); ok && t == "null" && len(m) == 1 {
					return true
				}
			}
		}
	}
	if t, ok := prop["type"].([]any); ok {
		for _, item := range t {
			if s, ok := item.(string); ok && s == "null" {
				return true
			}
		}
	}
	return false
}

func collapseNullables(node any) {
	collapseNullablesImpl(node, false)
}

// collapseNullablesImpl walks the schema collapsing anyOf-null and type-array-null.
// When skipTop is true, the top-level anyOf/type of the current node is left
// alone, but children are still processed. We set skipTop when descending into
// an `additionalProperties` schema, because nullability there carries meaning
// (e.g. `secrets` allows null placeholder values per the truss schema; collapsing
// would produce map[string]string which can't represent JSON null).
func collapseNullablesImpl(node any, skipTop bool) {
	switch v := node.(type) {
	case map[string]any:
		if !skipTop {
			if anyOf, ok := v["anyOf"].([]any); ok {
				var nonNull []any
				for _, item := range anyOf {
					if m, ok := item.(map[string]any); ok {
						if t, ok := m["type"].(string); ok && t == "null" && len(m) == 1 {
							continue
						}
					}
					nonNull = append(nonNull, item)
				}
				if len(nonNull) != len(anyOf) {
					if len(nonNull) == 1 {
						delete(v, "anyOf")
						if remaining, ok := nonNull[0].(map[string]any); ok {
							maps.Copy(v, remaining)
						}
					} else {
						v["anyOf"] = nonNull
					}
				}
			}
			if t, ok := v["type"].([]any); ok {
				var nonNull []string
				for _, item := range t {
					if s, ok := item.(string); ok && s != "null" {
						nonNull = append(nonNull, s)
					}
				}
				switch {
				case len(nonNull) == 1:
					v["type"] = nonNull[0]
				case len(nonNull) > 1:
					arr := make([]any, len(nonNull))
					for i, s := range nonNull {
						arr[i] = s
					}
					v["type"] = arr
				default:
					delete(v, "type")
				}
			}
		}
		for k, child := range v {
			collapseNullablesImpl(child, k == "additionalProperties")
		}
	case []any:
		for _, child := range v {
			collapseNullablesImpl(child, false)
		}
	}
}

// collapseMixedTypeUnions rewrites anyOf branches with distinct types, such as
// [{type:array,...}, {type:object,...}], to type:[array, object]. Branches
// without a plain type (e.g. $ref) are left to go-jsonschema's merge, and null
// branches are left to collapseNullables' handling.
func collapseMixedTypeUnions(node any) {
	switch v := node.(type) {
	case map[string]any:
		if anyOf, ok := v["anyOf"].([]any); ok {
			var types []any
			for _, item := range anyOf {
				branch, _ := item.(map[string]any)
				t, ok := branch["type"].(string)
				if !ok || t == "null" || slices.Contains(types, any(t)) {
					types = nil
					break
				}
				types = append(types, t)
			}
			if len(types) > 1 {
				delete(v, "anyOf")
				v["type"] = types
			}
		}
		for _, child := range v {
			collapseMixedTypeUnions(child)
		}
	case []any:
		for _, child := range v {
			collapseMixedTypeUnions(child)
		}
	}
}

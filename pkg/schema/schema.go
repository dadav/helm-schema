package schema

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/dadav/go-jsonpointer"
	"github.com/dadav/helm-schema/pkg/util"
	"github.com/norwoodj/helm-docs/pkg/helm"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// SchemaPrefix and CommentPrefix define the markers used for schema annotations in comments
const (
	SchemaPrefix     = "# @schema"
	SchemaRootPrefix = "# @schema.root"
	CommentPrefix    = "#"

	// CustomAnnotationPrefix marks custom annotations.
	// Custom annotations are extensions to the JSON Schema specification
	// See: https://json-schema.org/blog/posts/custom-annotations-will-continue
	CustomAnnotationPrefix = "x-"
)

// YAML tag constants used for type inference
const (
	nullTag      = "!!null"
	boolTag      = "!!bool"
	strTag       = "!!str"
	intTag       = "!!int"
	floatTag     = "!!float"
	timestampTag = "!!timestamp"
	arrayTag     = "!!seq"
	mapTag       = "!!map"
)

// Precompiled regex patterns for better performance
var (
	leadingCommentsRemover = regexp.MustCompile(`(?s)(?m)(?:.*\n{2,})+`)
	helmDocsTagsRemover    = regexp.MustCompile(`(?ms)(\r\n|\r|\n)?\s*@\w+(\s+--\s)?[^\n\r]*`)
	helmDocsPrefixRemover  = regexp.MustCompile(`(?m)^--\s?`)
)

// SchemaOrBool represents a JSON Schema field that can be either a boolean or a Schema object
type SchemaOrBool interface{}

// BoolOrArrayOfString represents a JSON Schema field that can be either a boolean or an array of strings
// Used primarily for the "required" field which can be either true/false or an array of required property names
type BoolOrArrayOfString struct {
	Strings []string
	Bool    bool
}

func NewBoolOrArrayOfString(arr []string, b bool) BoolOrArrayOfString {
	return BoolOrArrayOfString{
		Strings: arr,
		Bool:    b,
	}
}

func (s *BoolOrArrayOfString) UnmarshalJSON(value []byte) error {
	var multi []string
	if err := json.Unmarshal(value, &multi); err == nil {
		s.Strings = multi
		return nil
	}
	var single bool
	if err := json.Unmarshal(value, &single); err == nil {
		s.Bool = single
		return nil
	}
	return fmt.Errorf("required must be a boolean or an array of strings, got: %s", string(value))
}

func (s *BoolOrArrayOfString) MarshalJSON() ([]byte, error) {
	if len(s.Strings) > 0 {
		return json.Marshal(s.Strings)
	}
	// Return empty array - the Bool field is only used internally
	// to signal that the property should be added to parent's required list
	return json.Marshal([]string{})
}

func (s *BoolOrArrayOfString) UnmarshalYAML(value *yaml.Node) error {
	var multi []string
	if value.ShortTag() == arrayTag {
		for _, v := range value.Content {
			var typeStr string
			err := v.Decode(&typeStr)
			if err != nil {
				return err
			}
			multi = append(multi, typeStr)
		}
		s.Strings = multi
	} else if value.ShortTag() == boolTag {
		var single bool
		err := value.Decode(&single)
		if err != nil {
			return err
		}
		s.Bool = single
	} else {
		return fmt.Errorf("could not unmarshal %v to slice of string or bool", value.Content)
	}
	return nil
}

type StringOrArrayOfString []string

func (s *StringOrArrayOfString) UnmarshalYAML(value *yaml.Node) error {
	var multi []string
	if value.ShortTag() == arrayTag {
		for _, v := range value.Content {
			if v.ShortTag() == nullTag {
				multi = append(multi, "null")
			} else {
				var typeStr string
				err := v.Decode(&typeStr)
				if err != nil {
					return err
				}
				multi = append(multi, typeStr)
			}
		}
		*s = multi
	} else {
		var single string
		err := value.Decode(&single)
		if err != nil {
			return err
		}
		*s = []string{single}
	}
	return nil
}

func (s *StringOrArrayOfString) UnmarshalJSON(value []byte) error {
	var multi []string
	var single string

	if err := json.Unmarshal(value, &multi); err == nil {
		*s = multi
	} else if err := json.Unmarshal(value, &single); err == nil {
		*s = []string{single}
	}
	return nil
}

func (s *StringOrArrayOfString) MarshalJSON() ([]byte, error) {
	if len(*s) == 1 {
		return json.Marshal([]string(*s)[0])
	}
	return json.Marshal([]string(*s))
}

func ValidateType(t string) error {
	if t != "" &&
		t != "object" &&
		t != "string" &&
		t != "integer" &&
		t != "number" &&
		t != "array" &&
		t != "null" &&
		t != "boolean" {
		return fmt.Errorf("unsupported type %s", t)
	}
	return nil
}

func (s *StringOrArrayOfString) Validate() error {
	// Check if type is valid
	for _, t := range []string(*s) {
		err := ValidateType(t)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *StringOrArrayOfString) IsEmpty() bool {
	for _, t := range []string(*s) {
		if t == "" {
			return true
		}
	}
	return len(*s) == 0
}

func (s *StringOrArrayOfString) canDropRequired() bool {
	ss := *s
	return len(ss) == 1 && (ss[0] == "string" ||
		ss[0] == "number" || ss[0] == "boolean" ||
		ss[0] == "integer" || ss[0] == "null" ||
		ss[0] == "array")
}

func (s *StringOrArrayOfString) Matches(typeString string) bool {
	for _, t := range []string(*s) {
		if t == typeString {
			return true
		}
	}
	return false
}

// MarshalJSON custom marshal method for Schema. It inlines the CustomAnnotations fields
func (s *Schema) MarshalJSON() ([]byte, error) {
	// Create a map to hold all the fields
	type Alias Schema
	data := make(map[string]interface{})

	// Marshal the Schema struct (excluding CustomAnnotations)
	alias := (*Alias)(s)
	aliasJSON, err := json.Marshal(alias)
	if err != nil {
		return nil, err
	}

	// Unmarshal the JSON back into the map, keeping numbers exact
	decoder := json.NewDecoder(bytes.NewReader(aliasJSON))
	decoder.UseNumber()
	if err := decoder.Decode(&data); err != nil {
		return nil, err
	}

	// inline the CustomAnnotations fields
	for key, value := range s.CustomAnnotations {
		data[key] = value
	}

	delete(data, "CustomAnnotations")

	// Remove "required" if the schema type is not object
	if s.Type.canDropRequired() {
		delete(data, "required")
	}

	// Explicitly include const field when it was set to null
	// This handles the case where const: null in YAML should appear as "const": null in JSON
	if s.constWasSet && s.Const == nil {
		data["const"] = nil
	}

	// Marshal the final map into JSON
	return json.Marshal(data)
}

// Schema struct contains yaml tags for reading, json for writing (creating the jsonschema)
type Schema struct {
	AdditionalProperties SchemaOrBool           `yaml:"additionalProperties,omitempty" json:"additionalProperties,omitempty"`
	Default              interface{}            `yaml:"default,omitempty"              json:"default,omitempty"`
	Then                 *Schema                `yaml:"then,omitempty"                 json:"then,omitempty"`
	PatternProperties    map[string]*Schema     `yaml:"patternProperties,omitempty"    json:"patternProperties,omitempty"`
	Properties           map[string]*Schema     `yaml:"properties,omitempty"           json:"properties,omitempty"`
	If                   *Schema                `yaml:"if,omitempty"                   json:"if,omitempty"`
	Minimum              *float64               `yaml:"minimum,omitempty"              json:"minimum,omitempty"`
	MultipleOf           *float64               `yaml:"multipleOf,omitempty"           json:"multipleOf,omitempty"`
	ExclusiveMaximum     *float64               `yaml:"exclusiveMaximum,omitempty"     json:"exclusiveMaximum,omitempty"`
	Items                *Schema                `yaml:"items,omitempty"                json:"items,omitempty"`
	ExclusiveMinimum     *float64               `yaml:"exclusiveMinimum,omitempty"     json:"exclusiveMinimum,omitempty"`
	Maximum              *float64               `yaml:"maximum,omitempty"              json:"maximum,omitempty"`
	Else                 *Schema                `yaml:"else,omitempty"                 json:"else,omitempty"`
	Pattern              string                 `yaml:"pattern,omitempty"              json:"pattern,omitempty"`
	Const                interface{}            `yaml:"const,omitempty"                json:"const,omitempty"`
	ConstFromValue       bool                   `yaml:"const-from-value,omitempty"     json:"-"`
	Ref                  string                 `yaml:"$ref,omitempty"                 json:"$ref,omitempty"`
	Schema               string                 `yaml:"$schema,omitempty"              json:"$schema,omitempty"`
	Id                   string                 `yaml:"$id,omitempty"                  json:"$id,omitempty"`
	Comment              string                 `yaml:"$comment,omitempty"             json:"$comment,omitempty"`
	Format               string                 `yaml:"format,omitempty"               json:"format,omitempty"`
	Description          string                 `yaml:"description,omitempty"          json:"description,omitempty"`
	Title                string                 `yaml:"title,omitempty"                json:"title,omitempty"`
	ContentEncoding      string                 `yaml:"contentEncoding,omitempty"      json:"contentEncoding,omitempty"`
	ContentMediaType     string                 `yaml:"contentMediaType,omitempty"     json:"contentMediaType,omitempty"`
	Type                 StringOrArrayOfString  `yaml:"type,omitempty"                 json:"type,omitempty"`
	AnyOf                []*Schema              `yaml:"anyOf,omitempty"                json:"anyOf,omitempty"`
	AllOf                []*Schema              `yaml:"allOf,omitempty"                json:"allOf,omitempty"`
	OneOf                []*Schema              `yaml:"oneOf,omitempty"                json:"oneOf,omitempty"`
	Not                  *Schema                `yaml:"not,omitempty"                  json:"not,omitempty"`
	Examples             []interface{}          `yaml:"examples,omitempty"             json:"examples,omitempty"`
	Enum                 []interface{}          `yaml:"enum,omitempty"                 json:"enum,omitempty"`
	Definitions          map[string]*Schema     `yaml:"definitions,omitempty"          json:"definitions,omitempty"`
	HasData              bool                   `yaml:"-"                              json:"-"`
	Deprecated           bool                   `yaml:"deprecated,omitempty"           json:"deprecated,omitempty"`
	ReadOnly             bool                   `yaml:"readOnly,omitempty"             json:"readOnly,omitempty"`
	WriteOnly            bool                   `yaml:"writeOnly,omitempty"            json:"writeOnly,omitempty"`
	Required             BoolOrArrayOfString    `yaml:"required,omitempty"             json:"required,omitempty"`
	CustomAnnotations    map[string]interface{} `yaml:"-"                              json:",omitempty"`
	MinLength            *int                   `yaml:"minLength,omitempty"            json:"minLength,omitempty"`
	MaxLength            *int                   `yaml:"maxLength,omitempty"            json:"maxLength,omitempty"`
	MinItems             *int                   `yaml:"minItems,omitempty"             json:"minItems,omitempty"`
	MaxItems             *int                   `yaml:"maxItems,omitempty"             json:"maxItems,omitempty"`
	UniqueItems          bool                   `yaml:"uniqueItems,omitempty"          json:"uniqueItems,omitempty"`
	Contains             *Schema                `yaml:"contains,omitempty"             json:"contains,omitempty"`
	AdditionalItems      SchemaOrBool           `yaml:"additionalItems,omitempty"      json:"additionalItems,omitempty"`
	MinProperties        *int                   `yaml:"minProperties,omitempty"        json:"minProperties,omitempty"`
	MaxProperties        *int                   `yaml:"maxProperties,omitempty"        json:"maxProperties,omitempty"`
	PropertyNames        *Schema                `yaml:"propertyNames,omitempty"        json:"propertyNames,omitempty"`
	Dependencies         map[string]interface{} `yaml:"dependencies,omitempty"         json:"dependencies,omitempty"`
	constWasSet          bool                   `yaml:"-"                              json:"-"`
}

func NewSchema(schemaType string) *Schema {
	if schemaType == "" {
		return &Schema{}
	}

	return &Schema{
		Type:     []string{schemaType},
		Required: NewBoolOrArrayOfString([]string{}, false),
	}
}

// getJsonKeys returns a slice of all JSON tag values from the Schema struct fields.
// This is used to identify known fields during YAML unmarshaling to separate them
// from custom annotations.
func (s Schema) getJsonKeys() []string {
	result := []string{}
	t := reflect.TypeOf(s)

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		result = append(result, field.Tag.Get("json"))
	}
	return result
}

// UnmarshalYAML implements custom YAML unmarshaling for Schema objects.
// It handles both standard schema fields and custom annotations (prefixed with "x-").
// Custom annotations are stored in the CustomAnnotations map while standard fields
// are unmarshaled directly into the Schema struct.
func (s *Schema) UnmarshalYAML(node *yaml.Node) error {
	// Create an alias type to avoid recursion
	type schemaAlias Schema
	alias := new(schemaAlias)
	// copy all existing fields
	*alias = schemaAlias(*s)

	// Unmarshal known fields into alias
	if err := node.Decode(alias); err != nil {
		return err
	}

	// Initialize CustomAnnotations map
	alias.CustomAnnotations = make(map[string]interface{})

	knownKeys := s.getJsonKeys()

	// Iterate through all node fields
	for i := 0; i < len(node.Content)-1; i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]
		key := keyNode.Value

		// Track if const field was explicitly set (even to null)
		if key == "const" {
			alias.constWasSet = true
		}

		if slices.Contains(knownKeys, key) {
			continue
		}

		// Unmarshal unknown fields into the CustomAnnotations map
		if !strings.HasPrefix(key, CustomAnnotationPrefix) {
			continue
		}
		var value interface{}
		if err := valueNode.Decode(&value); err != nil {
			return err
		}
		alias.CustomAnnotations[key] = value
	}

	// Copy alias to the main struct
	*s = Schema(*alias)
	return nil
}

// UnmarshalJSON implements custom JSON unmarshaling for Schema objects.
// It handles "definitions" (Draft 7), "$defs" (Draft 2019-09+), custom
// annotations (prefixed with "x-"), and tracks explicit "const" fields.
func (s *Schema) UnmarshalJSON(data []byte) error {
	// Create an alias type to avoid recursion
	type schemaAlias Schema
	alias := new(schemaAlias)

	// Unmarshal known fields into alias
	if err := json.Unmarshal(data, alias); err != nil {
		return err
	}

	// Parse raw JSON to check for $defs, custom annotations, and const
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	// Handle $defs (Draft 2019-09+) - merge into Definitions
	if defsRaw, ok := raw["$defs"]; ok {
		var defs map[string]*Schema
		if err := json.Unmarshal(defsRaw, &defs); err != nil {
			return fmt.Errorf("failed to unmarshal $defs: %w", err)
		}
		// Merge $defs into Definitions
		if alias.Definitions == nil {
			alias.Definitions = make(map[string]*Schema)
		}
		for k, v := range defs {
			if _, exists := alias.Definitions[k]; !exists {
				alias.Definitions[k] = v
			}
		}
	}

	// Track if const field was explicitly set (even to null)
	if _, ok := raw["const"]; ok {
		alias.constWasSet = true
	}

	// Extract custom annotations (x-* prefixed keys)
	knownKeys := s.getJsonKeys()
	alias.CustomAnnotations = make(map[string]interface{})
	for key, rawValue := range raw {
		if !strings.HasPrefix(key, CustomAnnotationPrefix) {
			continue
		}
		if slices.Contains(knownKeys, key) {
			continue
		}
		var value interface{}
		if err := json.Unmarshal(rawValue, &value); err != nil {
			return fmt.Errorf("failed to unmarshal custom annotation %s: %w", key, err)
		}
		alias.CustomAnnotations[key] = value
	}

	// Copy alias to the main struct
	*s = Schema(*alias)

	// Rewrite $ref paths from $defs to definitions for Draft 7 compatibility
	s.rewriteDefsRefs()

	return nil
}

// HoistDefinitions collects all definitions from nested schemas and hoists them
// to the root level. This is necessary because $ref paths like "#/definitions/X"
// always reference the document root, not the local schema.
func (s *Schema) HoistDefinitions() {
	if s == nil {
		return
	}

	if s.Definitions == nil {
		s.Definitions = make(map[string]*Schema)
	}
	rootDefs := s.Definitions
	var walk func(*Schema)
	walk = func(current *Schema) {
		if current == nil {
			return
		}
		definitions := current.Definitions
		if current != s {
			current.Definitions = nil
		}
		for _, name := range slices.Sorted(maps.Keys(definitions)) {
			definition := definitions[name]
			walk(definition)
			if existing, ok := rootDefs[name]; ok {
				existingJSON, existingErr := json.Marshal(existing)
				definitionJSON, definitionErr := json.Marshal(definition)
				if existingErr != nil || definitionErr != nil || string(existingJSON) != string(definitionJSON) {
					log.WithField("definition", name).Warn("Conflicting schema definition; keeping the first definition")
				}
			} else {
				rootDefs[name] = definition
			}
		}

		var children []*Schema
		for _, properties := range []map[string]*Schema{current.Properties, current.PatternProperties} {
			for _, name := range slices.Sorted(maps.Keys(properties)) {
				children = append(children, properties[name])
			}
		}
		children = append(children, current.Items, current.Contains, current.PropertyNames, current.If, current.Then, current.Else, current.Not)
		children = append(children, current.AllOf...)
		children = append(children, current.AnyOf...)
		children = append(children, current.OneOf...)
		for _, child := range children {
			walk(child)
		}
		for _, value := range []*SchemaOrBool{&current.AdditionalProperties, &current.AdditionalItems} {
			switch child := (*value).(type) {
			case *Schema:
				walk(child)
			case Schema:
				walk(&child)
				*value = child
			}
		}
	}
	walk(s)
}

// rewriteDefsRefs recursively rewrites $ref paths from "#/$defs/" to "#/definitions/"
// for JSON Schema Draft 7 compatibility.
func (s *Schema) rewriteDefsRefs() {
	if s == nil {
		return
	}

	rewrite := func(ref string) string {
		if pointer, ok := strings.CutPrefix(ref, "#/$defs/"); ok {
			return "#/definitions/" + pointer
		}
		return ref
	}
	s.Ref = rewrite(s.Ref)

	// Recursively process all nested schemas
	for _, prop := range s.Properties {
		prop.rewriteDefsRefs()
	}
	for _, prop := range s.PatternProperties {
		prop.rewriteDefsRefs()
	}
	for _, def := range s.Definitions {
		def.rewriteDefsRefs()
	}
	if s.Items != nil {
		s.Items.rewriteDefsRefs()
	}
	if s.Contains != nil {
		s.Contains.rewriteDefsRefs()
	}
	if s.PropertyNames != nil {
		s.PropertyNames.rewriteDefsRefs()
	}
	if s.If != nil {
		s.If.rewriteDefsRefs()
	}
	if s.Then != nil {
		s.Then.rewriteDefsRefs()
	}
	if s.Else != nil {
		s.Else.rewriteDefsRefs()
	}
	if s.Not != nil {
		s.Not.rewriteDefsRefs()
	}
	for _, schema := range s.AllOf {
		schema.rewriteDefsRefs()
	}
	for _, schema := range s.AnyOf {
		schema.rewriteDefsRefs()
	}
	for _, schema := range s.OneOf {
		schema.rewriteDefsRefs()
	}

	for name, dependency := range s.Dependencies {
		s.Dependencies[name] = copySchemaValue(dependency, rewrite)
	}

	// Handle AdditionalProperties and AdditionalItems when they are schemas
	if s.AdditionalProperties != nil {
		switch v := s.AdditionalProperties.(type) {
		case *Schema:
			v.rewriteDefsRefs()
		case Schema:
			v.rewriteDefsRefs()
			s.AdditionalProperties = v
		case map[string]interface{}:
			rewritten := copySchemaValue(v, rewrite)
			s.AdditionalProperties = rewritten
		}
	}
	if s.AdditionalItems != nil {
		switch v := s.AdditionalItems.(type) {
		case *Schema:
			v.rewriteDefsRefs()
		case Schema:
			v.rewriteDefsRefs()
			s.AdditionalItems = v
		case map[string]interface{}:
			rewritten := copySchemaValue(v, rewrite)
			s.AdditionalItems = rewritten
		}
	}
}

// Set sets the HasData field to true
func (s *Schema) Set() {
	s.HasData = true
}

// DisableRequiredProperties recursively disables all required property validations throughout the schema.
// This includes:
// - Setting the root schema's required field to an empty array
// - Recursively disabling required properties in all nested schemas (properties, items, etc.)
// - Handling all conditional schemas (if/then/else)
// - Processing all composition schemas (anyOf/oneOf/allOf)
func (s *Schema) DisableRequiredProperties() {
	s.Required = NewBoolOrArrayOfString([]string{}, false)
	for _, v := range s.Properties {
		v.DisableRequiredProperties()
	}
	for _, v := range s.PatternProperties {
		v.DisableRequiredProperties()
	}
	if s.Items != nil {
		s.Items.DisableRequiredProperties()
	}

	if s.AnyOf != nil {
		for _, v := range s.AnyOf {
			v.DisableRequiredProperties()
		}
	}
	if s.OneOf != nil {
		for _, v := range s.OneOf {
			v.DisableRequiredProperties()
		}
	}
	if s.AllOf != nil {
		for _, v := range s.AllOf {
			v.DisableRequiredProperties()
		}
	}
	if s.If != nil {
		s.If.DisableRequiredProperties()
	}
	if s.Else != nil {
		s.Else.DisableRequiredProperties()
	}
	if s.Then != nil {
		s.Then.DisableRequiredProperties()
	}
	if s.Not != nil {
		s.Not.DisableRequiredProperties()
	}

	// Add handling for AdditionalProperties when it's a Schema
	if s.AdditionalProperties != nil {
		switch v := s.AdditionalProperties.(type) {
		case *Schema:
			v.DisableRequiredProperties()
		case Schema:
			v.DisableRequiredProperties()
			s.AdditionalProperties = v
		}
	}

	// Handle Contains schema
	if s.Contains != nil {
		s.Contains.DisableRequiredProperties()
	}

	// Handle PropertyNames schema
	if s.PropertyNames != nil {
		s.PropertyNames.DisableRequiredProperties()
	}

	// Handle AdditionalItems when it's a Schema
	if s.AdditionalItems != nil {
		switch v := s.AdditionalItems.(type) {
		case *Schema:
			v.DisableRequiredProperties()
		case Schema:
			v.DisableRequiredProperties()
			s.AdditionalItems = v
		}
	}

	// Handle Definitions
	for _, v := range s.Definitions {
		v.DisableRequiredProperties()
	}
}

// GetPropertyAtPath navigates a dot-separated path and returns the schema at that location.
// Returns nil if any part of the path doesn't exist. Empty path segments are skipped.
func (s *Schema) GetPropertyAtPath(path string) *Schema {
	if s == nil || path == "" {
		return s
	}

	parts := strings.Split(path, ".")
	current := s

	for _, part := range parts {
		if part == "" {
			continue // Skip empty segments (e.g., "foo..bar" or ".foo")
		}
		if current.Properties == nil {
			return nil
		}
		prop, ok := current.Properties[part]
		if !ok {
			return nil
		}
		current = prop
	}

	return current
}

// SetPropertyAtPath navigates a dot-separated path and ensures all intermediate schemas exist.
// Creates intermediate object schemas as needed. Returns the schema at the final path location.
// If the path is empty, returns the current schema. Empty path segments are skipped.
func (s *Schema) SetPropertyAtPath(path string) *Schema {
	if s == nil || path == "" {
		return s
	}

	parts := strings.Split(path, ".")
	current := s

	for _, part := range parts {
		if part == "" {
			continue // Skip empty segments (e.g., "foo..bar" or ".foo")
		}
		if current.Properties == nil {
			current.Properties = make(map[string]*Schema)
		}
		if _, ok := current.Properties[part]; !ok {
			current.Properties[part] = &Schema{
				Type:       []string{"object"},
				Title:      part,
				Properties: make(map[string]*Schema),
			}
		}
		current = current.Properties[part]
	}

	return current
}

// ToJson converts the data to raw json
func (s Schema) ToJson() ([]byte, error) {
	res, err := json.MarshalIndent(&s, "", "  ")
	if err != nil {
		return nil, err
	}
	return res, nil
}

// Supported format values according to JSON Schema specification
const (
	FormatDateTime       = "date-time"
	FormatTime           = "time"
	FormatDate           = "date"
	FormatDuration       = "duration"
	FormatEmail          = "email"
	FormatIDNEmail       = "idn-email"
	FormatHostname       = "hostname"
	FormatIDNHostname    = "idn-hostname"
	FormatIPv4           = "ipv4"
	FormatIPv6           = "ipv6"
	FormatUUID           = "uuid"
	FormatURI            = "uri"
	FormatURIReference   = "uri-reference"
	FormatIRI            = "iri"
	FormatIRIReference   = "iri-reference"
	FormatURITemplate    = "uri-template"
	FormatJSONPointer    = "json-pointer"
	FormatRelJSONPointer = "relative-json-pointer"
	FormatRegex          = "regex"
)

// Validate performs comprehensive validation of the schema
func (s Schema) Validate() error {
	// Validate schema syntax
	if err := s.validateSchemaSyntax(); err != nil {
		return err
	}

	// Validate type constraints
	if err := s.validateTypeConstraints(); err != nil {
		return err
	}

	// Validate numeric constraints
	if err := s.validateNumericConstraints(); err != nil {
		return err
	}

	// Validate string constraints
	if err := s.validateStringConstraints(); err != nil {
		return err
	}

	// Validate array constraints
	if err := s.validateArrayConstraints(); err != nil {
		return err
	}

	// Validate object constraints
	if err := s.validateObjectConstraints(); err != nil {
		return err
	}

	// Validate nested schemas
	if err := s.validateNestedSchemas(); err != nil {
		return err
	}

	return nil
}

func (s Schema) validateSchemaSyntax() error {
	// Note: this runs per annotation subschema during parsing, where fragment
	// refs like #/definitions/foo legitimately point outside the subschema. Full
	// Draft 7 compilation of the final merged schema happens once per chart in
	// cmd/helm-schema/main.go instead.
	return s.Type.Validate()
}

func (s Schema) validateTypeConstraints() error {
	return nil
}

func (s Schema) validateNumericConstraints() error {
	if !s.hasNumericConstraints() {
		return nil
	}

	if !s.Type.IsEmpty() && !s.Type.Matches("number") && !s.Type.Matches("integer") {
		return fmt.Errorf("numeric constraints can only be used with number or integer types, got %v", s.Type)
	}

	if s.MultipleOf != nil && *s.MultipleOf <= 0 {
		return errors.New("multipleOf must be greater than 0")
	}

	if s.Minimum != nil && s.ExclusiveMinimum != nil {
		return errors.New("cannot use both minimum and exclusiveMinimum")
	}

	if s.Maximum != nil && s.ExclusiveMaximum != nil {
		return errors.New("cannot use both maximum and exclusiveMaximum")
	}

	// Validate min <= max when both are specified
	if s.Minimum != nil && s.Maximum != nil && *s.Minimum > *s.Maximum {
		return fmt.Errorf("minimum (%v) cannot be greater than maximum (%v)", *s.Minimum, *s.Maximum)
	}

	if s.ExclusiveMinimum != nil && s.ExclusiveMaximum != nil && *s.ExclusiveMinimum >= *s.ExclusiveMaximum {
		return fmt.Errorf("exclusiveMinimum (%v) must be less than exclusiveMaximum (%v)", *s.ExclusiveMinimum, *s.ExclusiveMaximum)
	}

	return nil
}

func (s Schema) validateStringConstraints() error {
	if s.Pattern != "" {
		if !s.Type.IsEmpty() && !s.Type.Matches("string") {
			return fmt.Errorf("pattern can only be used with string type, got %v", s.Type)
		}
		// Validate that pattern is a valid regex
		if _, err := regexp.Compile(s.Pattern); err != nil {
			return fmt.Errorf("invalid pattern regex: %w", err)
		}
	}

	// Validate minLength/maxLength are only used with string type
	if s.MinLength != nil || s.MaxLength != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("string") {
			return fmt.Errorf("minLength/maxLength can only be used with string type, got %v", s.Type)
		}
	}

	if s.MaxLength != nil && s.MinLength != nil && *s.MinLength > *s.MaxLength {
		return fmt.Errorf("minLength (%d) cannot be greater than maxLength (%d)", *s.MinLength, *s.MaxLength)
	}

	if s.MinLength != nil && *s.MinLength < 0 {
		return errors.New("minLength must be non-negative")
	}

	if s.MaxLength != nil && *s.MaxLength < 0 {
		return errors.New("maxLength must be non-negative")
	}

	// Validate contentEncoding and contentMediaType are only used with string type
	if s.ContentEncoding != "" || s.ContentMediaType != "" {
		if !s.Type.IsEmpty() && !s.Type.Matches("string") {
			return fmt.Errorf("contentEncoding/contentMediaType can only be used with string type, got %v", s.Type)
		}
	}

	return nil
}

func (s Schema) validateArrayConstraints() error {
	if s.Items != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("array") {
			return fmt.Errorf("items can only be used with array type, got %v", s.Type)
		}

		if err := s.Items.Validate(); err != nil {
			return fmt.Errorf("invalid items schema: %w", err)
		}
	}

	if s.MinItems != nil || s.MaxItems != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("array") {
			return fmt.Errorf("minItems/maxItems can only be used with array type, got %v", s.Type)
		}

		if s.MinItems != nil && s.MaxItems != nil && *s.MaxItems < *s.MinItems {
			return fmt.Errorf("maxItems (%d) cannot be less than minItems (%d)", *s.MaxItems, *s.MinItems)
		}
	}

	if s.MinItems != nil && *s.MinItems < 0 {
		return errors.New("minItems must be non-negative")
	}

	if s.MaxItems != nil && *s.MaxItems < 0 {
		return errors.New("maxItems must be non-negative")
	}

	// Note: uniqueItems is a boolean that doesn't require type validation.
	// Per JSON Schema spec, keywords are ignored if the type doesn't match.

	// Validate contains
	if s.Contains != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("array") {
			return fmt.Errorf("contains can only be used with array type, got %v", s.Type)
		}
		if err := s.Contains.Validate(); err != nil {
			return fmt.Errorf("invalid contains schema: %w", err)
		}
	}

	// Validate additionalItems
	if s.AdditionalItems != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("array") {
			return fmt.Errorf("additionalItems can only be used with array type, got %v", s.Type)
		}
		switch v := s.AdditionalItems.(type) {
		case *Schema:
			if err := v.Validate(); err != nil {
				return fmt.Errorf("invalid additionalItems schema: %w", err)
			}
		case Schema:
			if err := v.Validate(); err != nil {
				return fmt.Errorf("invalid additionalItems schema: %w", err)
			}
		case bool:
			// Boolean is valid
		case map[string]interface{}:
			// When unmarshaled from YAML, a schema object becomes map[string]interface{}
			// Convert and validate it
			schemaBytes, err := json.Marshal(v)
			if err != nil {
				return fmt.Errorf("invalid additionalItems schema: %w", err)
			}
			var itemsSchema Schema
			if err := json.Unmarshal(schemaBytes, &itemsSchema); err != nil {
				return fmt.Errorf("invalid additionalItems schema: %w", err)
			}
			if err := itemsSchema.Validate(); err != nil {
				return fmt.Errorf("invalid additionalItems schema: %w", err)
			}
		default:
			return fmt.Errorf("additionalItems must be a boolean or schema, got %T", s.AdditionalItems)
		}
	}

	return nil
}

func (s Schema) validateObjectConstraints() error {
	// Validate minProperties/maxProperties
	if s.MinProperties != nil || s.MaxProperties != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("object") {
			return fmt.Errorf("minProperties/maxProperties can only be used with object type, got %v", s.Type)
		}

		if s.MinProperties != nil && *s.MinProperties < 0 {
			return errors.New("minProperties must be non-negative")
		}

		if s.MaxProperties != nil && *s.MaxProperties < 0 {
			return errors.New("maxProperties must be non-negative")
		}

		if s.MinProperties != nil && s.MaxProperties != nil && *s.MaxProperties < *s.MinProperties {
			return fmt.Errorf("maxProperties (%d) cannot be less than minProperties (%d)", *s.MaxProperties, *s.MinProperties)
		}
	}

	// Validate propertyNames
	if s.PropertyNames != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("object") {
			return fmt.Errorf("propertyNames can only be used with object type, got %v", s.Type)
		}
		if err := s.PropertyNames.Validate(); err != nil {
			return fmt.Errorf("invalid propertyNames schema: %w", err)
		}
	}

	// Validate additionalProperties type check
	if s.AdditionalProperties != nil {
		if !s.Type.IsEmpty() && !s.Type.Matches("object") {
			return fmt.Errorf("additionalProperties can only be used with object type, got %v", s.Type)
		}
		switch v := s.AdditionalProperties.(type) {
		case *Schema:
			if err := v.Validate(); err != nil {
				return fmt.Errorf("invalid additionalProperties schema: %w", err)
			}
		case Schema:
			if err := v.Validate(); err != nil {
				return fmt.Errorf("invalid additionalProperties schema: %w", err)
			}
		case bool:
			// Boolean is valid
		case map[string]interface{}:
			// When unmarshaled from YAML, a schema object becomes map[string]interface{}
			// Convert and validate it
			schemaBytes, err := json.Marshal(v)
			if err != nil {
				return fmt.Errorf("invalid additionalProperties schema: %w", err)
			}
			var propsSchema Schema
			if err := json.Unmarshal(schemaBytes, &propsSchema); err != nil {
				return fmt.Errorf("invalid additionalProperties schema: %w", err)
			}
			if err := propsSchema.Validate(); err != nil {
				return fmt.Errorf("invalid additionalProperties schema: %w", err)
			}
		default:
			return fmt.Errorf("additionalProperties must be a boolean or schema, got %T", s.AdditionalProperties)
		}
	}

	// Validate patternProperties patterns
	for pattern, patternSchema := range s.PatternProperties {
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("invalid pattern in patternProperties '%s': %w", pattern, err)
		}
		if patternSchema != nil {
			if err := patternSchema.Validate(); err != nil {
				return fmt.Errorf("invalid schema in patternProperties[%s]: %w", pattern, err)
			}
		}
	}

	// Validate dependencies
	for depKey, depValue := range s.Dependencies {
		switch v := depValue.(type) {
		case []interface{}:
			// Array of property names - validate they are strings
			for i, item := range v {
				if _, ok := item.(string); !ok {
					return fmt.Errorf("dependencies[%s][%d] must be a string, got %T", depKey, i, item)
				}
			}
		case map[string]interface{}:
			// Schema - convert and validate
			schemaBytes, err := json.Marshal(v)
			if err != nil {
				return fmt.Errorf("invalid schema in dependencies[%s]: %w", depKey, err)
			}
			var depSchema Schema
			if err := json.Unmarshal(schemaBytes, &depSchema); err != nil {
				return fmt.Errorf("invalid schema in dependencies[%s]: %w", depKey, err)
			}
			if err := depSchema.Validate(); err != nil {
				return fmt.Errorf("invalid schema in dependencies[%s]: %w", depKey, err)
			}
		default:
			return fmt.Errorf("dependencies[%s] must be an array of strings or a schema, got %T", depKey, depValue)
		}
	}

	return nil
}

func (s Schema) validateNestedSchemas() error {
	// Validate combinatorial schemas
	for _, schemas := range [][]*Schema{s.AllOf, s.AnyOf, s.OneOf} {
		for _, schema := range schemas {
			if err := schema.Validate(); err != nil {
				return err
			}
		}
	}

	// Validate conditional schemas
	for _, schema := range []*Schema{s.If, s.Then, s.Else, s.Not} {
		if schema != nil {
			if err := schema.Validate(); err != nil {
				return err
			}
		}
	}

	// Validate definitions
	for name, defSchema := range s.Definitions {
		if defSchema != nil {
			if err := defSchema.Validate(); err != nil {
				return fmt.Errorf("invalid schema in definitions[%s]: %w", name, err)
			}
		}
	}

	// Validate nested properties
	for name, propSchema := range s.Properties {
		if propSchema != nil {
			if err := propSchema.Validate(); err != nil {
				return fmt.Errorf("invalid schema in properties[%s]: %w", name, err)
			}
		}
	}

	return nil
}

func (s Schema) hasNumericConstraints() bool {
	return s.Minimum != nil || s.Maximum != nil ||
		s.ExclusiveMinimum != nil || s.ExclusiveMaximum != nil ||
		s.MultipleOf != nil
}

var possibleSkipFields = []string{"type", "title", "description", "required", "default", "additionalProperties"}

type SkipAutoGenerationConfig struct {
	Type, Title, Description, Required, Default, AdditionalProperties bool
}

func NewSkipAutoGenerationConfig(flag []string) (*SkipAutoGenerationConfig, error) {
	var config SkipAutoGenerationConfig

	var invalidFlags []string

	for _, fieldName := range flag {
		if !slices.Contains(possibleSkipFields, fieldName) {
			invalidFlags = append(invalidFlags, fieldName)
		}
		if fieldName == "type" {
			config.Type = true
		}
		if fieldName == "title" {
			config.Title = true
		}
		if fieldName == "description" {
			config.Description = true
		}
		if fieldName == "required" {
			config.Required = true
		}
		if fieldName == "default" {
			config.Default = true
		}
		if fieldName == "additionalProperties" {
			config.AdditionalProperties = true
		}
	}

	if len(invalidFlags) != 0 {
		return nil, fmt.Errorf("unsupported field names '%s' for skipping auto-generation", strings.Join(invalidFlags, "', '"))
	}

	return &config, nil
}

func typeFromTag(tag string) ([]string, error) {
	switch tag {
	case nullTag:
		return []string{"null"}, nil
	case boolTag:
		return []string{"boolean"}, nil
	case strTag:
		return []string{"string"}, nil
	case intTag:
		return []string{"integer"}, nil
	case floatTag:
		return []string{"number"}, nil
	case timestampTag:
		return []string{"string"}, nil
	case arrayTag:
		return []string{"array"}, nil
	case mapTag:
		return []string{"object"}, nil
	}
	return []string{}, fmt.Errorf("unsupported yaml tag found: %s", tag)
}

// FixRequiredProperties iterates over the properties and checks if required has a boolean value.
// Then the property is added to the parents required property list
func FixRequiredProperties(schema *Schema) error {
	if schema.Properties != nil {
		for _, propName := range slices.Sorted(maps.Keys(schema.Properties)) {
			propValue := schema.Properties[propName]
			FixRequiredProperties(propValue)
			if propValue.Required.Bool && !slices.Contains(schema.Required.Strings, propName) {
				schema.Required.Strings = append(schema.Required.Strings, propName)
			}
		}
	}

	if schema.Then != nil {
		FixRequiredProperties(schema.Then)
	}

	if schema.If != nil {
		FixRequiredProperties(schema.If)
	}

	if schema.Else != nil {
		FixRequiredProperties(schema.Else)
	}

	if schema.Items != nil {
		FixRequiredProperties(schema.Items)
	}

	if schema.AdditionalProperties != nil {
		switch v := schema.AdditionalProperties.(type) {
		case *Schema:
			FixRequiredProperties(v)
		case Schema:
			FixRequiredProperties(&v)
			schema.AdditionalProperties = v
		}
	}

	if len(schema.AnyOf) > 0 {
		for _, subSchema := range schema.AnyOf {
			FixRequiredProperties(subSchema)
		}
	}

	if len(schema.AllOf) > 0 {
		for _, subSchema := range schema.AllOf {
			FixRequiredProperties(subSchema)
		}
	}

	if len(schema.OneOf) > 0 {
		for _, subSchema := range schema.OneOf {
			FixRequiredProperties(subSchema)
		}
	}

	if schema.Not != nil {
		FixRequiredProperties(schema.Not)
	}

	// Handle Contains schema
	if schema.Contains != nil {
		FixRequiredProperties(schema.Contains)
	}

	// Handle PropertyNames schema
	if schema.PropertyNames != nil {
		FixRequiredProperties(schema.PropertyNames)
	}

	// Handle AdditionalItems when it's a Schema
	if schema.AdditionalItems != nil {
		switch v := schema.AdditionalItems.(type) {
		case *Schema:
			FixRequiredProperties(v)
		case Schema:
			FixRequiredProperties(&v)
			schema.AdditionalItems = v
		}
	}

	// Handle Definitions
	for _, defSchema := range schema.Definitions {
		FixRequiredProperties(defSchema)
	}

	// Handle PatternProperties
	for _, patternSchema := range schema.PatternProperties {
		FixRequiredProperties(patternSchema)
	}

	return nil
}

// applyRootSchemaProperties copies root-level schema properties from source to target.
// Used for applying @schema.root annotations. Local $refs in source must already be resolved.
func (s *Schema) applyRootSchemaProperties(source *Schema) error {
	if source.Title != "" {
		s.Title = source.Title
	}
	if source.Description != "" {
		s.Description = source.Description
	}
	if source.Ref != "" {
		s.Ref = source.Ref
	}
	if len(source.Examples) > 0 {
		s.Examples = source.Examples
	}
	if source.Deprecated {
		s.Deprecated = source.Deprecated
	}
	if source.ReadOnly {
		s.ReadOnly = source.ReadOnly
	}
	if source.WriteOnly {
		s.WriteOnly = source.WriteOnly
	}
	if source.AdditionalProperties != nil {
		s.AdditionalProperties = source.AdditionalProperties
	}
	if len(source.Required.Strings) > 0 || source.Required.Bool {
		s.Required = source.Required
	}
	if len(source.PatternProperties) > 0 {
		if s.PatternProperties == nil {
			s.PatternProperties = make(map[string]*Schema)
		}
		for k, v := range source.PatternProperties {
			s.PatternProperties[k] = v
		}
	}
	if len(source.Definitions) > 0 {
		if s.Definitions == nil {
			s.Definitions = make(map[string]*Schema)
		}
		for k, v := range source.Definitions {
			s.Definitions[k] = v
		}
	}
	if len(source.AllOf) > 0 {
		s.AllOf = source.AllOf
	}
	if len(source.AnyOf) > 0 {
		s.AnyOf = source.AnyOf
	}
	if len(source.OneOf) > 0 {
		s.OneOf = source.OneOf
	}
	if source.Not != nil {
		s.Not = source.Not
	}
	if len(source.CustomAnnotations) > 0 {
		if s.CustomAnnotations == nil {
			s.CustomAnnotations = make(map[string]interface{})
		}
		for k, v := range source.CustomAnnotations {
			s.CustomAnnotations[k] = v
		}
	}
	return nil
}

// GetRootSchemaFromComment parses root-level schema annotations (marked with @schema.root)
// from a comment and returns the schema, the remaining comment (without root annotations),
// and any error. Root schema annotations are useful for applying schema properties to the
// entire values file rather than individual keys.
func GetRootSchemaFromComment(comment string) (Schema, string, error) {
	var result Schema
	scanner := bufio.NewScanner(strings.NewReader(comment))
	rootSchemaLines := []string{}
	remainingCommentLines := []string{}
	insideRootSchemaBlock := false
	foundRootSchema := false

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, SchemaRootPrefix) {
			insideRootSchemaBlock = !insideRootSchemaBlock
			foundRootSchema = true
			continue
		}
		if insideRootSchemaBlock {
			content := strings.TrimPrefix(line, CommentPrefix)
			rootSchemaLines = append(rootSchemaLines, strings.TrimPrefix(strings.TrimPrefix(content, CommentPrefix), " "))
			result.Set()
		} else {
			remainingCommentLines = append(remainingCommentLines, line)
		}
	}

	if insideRootSchemaBlock {
		return result, "",
			fmt.Errorf("unclosed root schema block found in comment: %s", comment)
	}

	if foundRootSchema {
		err := yaml.Unmarshal([]byte(strings.Join(rootSchemaLines, "\n")), &result)
		if err != nil {
			return result, "", err
		}
	}

	if result.HasData && result.Ref == "" {
		FixRequiredProperties(&result)
	}
	return result, strings.Join(remainingCommentLines, "\n"), nil
}

// GetSchemaFromComment parses the annotations from the given comment
func GetSchemaFromComment(comment string) (Schema, string, error) {
	var result Schema
	scanner := bufio.NewScanner(strings.NewReader(comment))
	description := []string{}
	rawSchema := []string{}
	insideSchemaBlock := false

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, SchemaPrefix) {
			insideSchemaBlock = !insideSchemaBlock
			continue
		}
		if insideSchemaBlock {
			content := strings.TrimPrefix(line, CommentPrefix)
			rawSchema = append(rawSchema, strings.TrimPrefix(strings.TrimPrefix(content, CommentPrefix), " "))
			result.Set()
		} else {
			description = append(description, strings.TrimPrefix(strings.TrimPrefix(line, CommentPrefix), " "))
		}
	}

	if insideSchemaBlock {
		return result, "",
			fmt.Errorf("unclosed schema block found in comment: %s", comment)
	}

	err := yaml.Unmarshal([]byte(strings.Join(rawSchema, "\n")), &result)
	if err != nil {
		return result, "", err
	}

	return result, strings.Join(description, "\n"), nil
}

// YamlToSchema recursively parses a YAML node and creates a JSON Schema from it
// Parameters:
//   - valuesPath: path to the values file being processed
//   - node: current YAML node being processed
//   - keepFullComment: whether to preserve all comment text
//   - helmDocsCompatibilityMode: whether to parse helm-docs annotations
//   - dontRemoveHelmDocsPrefix: whether to keep helm-docs prefixes in comments
//   - skipAutoGeneration: configuration for which fields should not be auto-generated
//   - parentRequiredProperties: list of required properties to populate in parent
//
// Returns:
//   - The generated Schema and any error encountered during parsing
func YamlToSchema(
	valuesPath string,
	node *yaml.Node,
	keepFullComment bool,
	helmDocsCompatibilityMode bool,
	dontRemoveHelmDocsPrefix bool,
	dontAddGlobal bool,
	skipAutoGeneration *SkipAutoGenerationConfig,
	parentRequiredProperties *[]string,
) (*Schema, error) {
	if skipAutoGeneration == nil {
		skipAutoGeneration = &SkipAutoGenerationConfig{}
	}
	schema := NewSchema("object")

	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) != 1 {
			return nil, fmt.Errorf("unexpected yaml document structure: expected 1 content node, got %d", len(node.Content))
		}

		schema.Schema = "http://json-schema.org/draft-07/schema#"

		// Check document-level HeadComment for @schema.root (handles blank-line separated case)
		if node.HeadComment != "" {
			if docRootSchema, _, err := GetRootSchemaFromComment(node.HeadComment); err != nil {
				return nil, fmt.Errorf("error parsing root schema from document comment: %w", err)
			} else if docRootSchema.HasData {
				if err := handleSchemaRefs(&docRootSchema, valuesPath); err != nil {
					return nil, fmt.Errorf("error resolving $ref in root schema from document comment: %w", err)
				}
				if err := schema.applyRootSchemaProperties(&docRootSchema); err != nil {
					return nil, fmt.Errorf("error applying root schema from document comment: %w", err)
				}
				if err := docRootSchema.Validate(); err != nil {
					return nil, fmt.Errorf("error validating root schema from document comment: %w", err)
				}
			}
		}

		childSchema, err := YamlToSchema(
			valuesPath,
			node.Content[0],
			keepFullComment,
			helmDocsCompatibilityMode,
			dontRemoveHelmDocsPrefix,
			dontAddGlobal,
			skipAutoGeneration,
			&schema.Required.Strings,
		)
		if err != nil {
			return nil, err
		}

		schema.Properties = childSchema.Properties

		// Apply root schema properties from child if they were set
		if err := schema.applyRootSchemaProperties(childSchema); err != nil {
			return nil, fmt.Errorf("error applying root schema properties from child: %w", err)
		}

		if _, ok := schema.Properties["global"]; !ok && !dontAddGlobal {
			// global key must be present, otherwise helm lint will fail
			if schema.Properties == nil {
				schema.Properties = make(map[string]*Schema)
			}
			schema.Properties["global"] = NewSchema(
				"object",
			)
			if !skipAutoGeneration.Title {
				schema.Properties["global"].Title = "global"
			}
			if !skipAutoGeneration.Description {
				schema.Properties["global"].Description = "Global values are values that can be accessed from any chart or subchart by exactly the same name."
			}
		}

		// always disable on top level (unless root schema specifies otherwise)
		if !skipAutoGeneration.AdditionalProperties && schema.AdditionalProperties == nil {
			schema.AdditionalProperties = new(bool)
		}
	case yaml.MappingNode:
		// Check if the first key has root schema annotations (only for root-level mappings)
		if len(node.Content) > 0 && parentRequiredProperties != nil {
			firstKeyNode := node.Content[0]

			// Try to extract root schema annotations (adjacent to first key)
			rootSchema, remainingComment, err := GetRootSchemaFromComment(firstKeyNode.HeadComment)
			if err != nil {
				return nil, fmt.Errorf("error parsing root schema comment: %w", err)
			}

			if rootSchema.HasData {
				if err := handleSchemaRefs(&rootSchema, valuesPath); err != nil {
					return nil, fmt.Errorf("error resolving $ref in root schema: %w", err)
				}
				if err := schema.applyRootSchemaProperties(&rootSchema); err != nil {
					return nil, fmt.Errorf("error applying root schema: %w", err)
				}
				if err := rootSchema.Validate(); err != nil {
					return nil, fmt.Errorf("error validating root schema: %w", err)
				}
				// Update the first key's comment to exclude the root schema annotations
				firstKeyNode.HeadComment = remainingComment
			}
		}

		content, err := expandedMappingContent(node)
		if err != nil {
			return nil, err
		}
		for i := 0; i < len(content); i += 2 {
			keyNode := content[i]
			valueNode := content[i+1]

			if valueNode.Kind == yaml.AliasNode {
				valueNode = valueNode.Alias
			}

			comment := keyNode.HeadComment
			if !keepFullComment {
				comment = leadingCommentsRemover.ReplaceAllString(comment, "")
			}

			keyNodeSchema, description, err := GetSchemaFromComment(comment)
			if err != nil {
				return nil, fmt.Errorf("error parsing comment of key %s: %w", keyNode.Value, err)
			}

			if helmDocsCompatibilityMode {
				_, helmDocsValue := helm.ParseComment(strings.Split(keyNode.HeadComment, "\n"))
				if helmDocsValue.Default != "" {
					keyNodeSchema.Set()
					keyNodeSchema.Default = helmDocsValue.Default
				}
				if helmDocsValue.Description != "" {
					keyNodeSchema.Set()
					keyNodeSchema.Description = helmDocsValue.Description
				}
				if helmDocsValue.ValueType != "" {
					helmDocsType, err := helmDocsTypeToSchemaType(helmDocsValue.ValueType)
					if err != nil {
						log.Warnln(err)
					} else {
						keyNodeSchema.Set()
						keyNodeSchema.Type = helmDocsType
					}
				}
			}

			if !dontRemoveHelmDocsPrefix {
				// remove all lines containing helm-docs @tags, like @ignored, or one of those:
				// https://github.com/norwoodj/helm-docs/blob/v1.14.2/pkg/helm/chart_info.go#L18-L24
				description = helmDocsTagsRemover.ReplaceAllString(description, "")
				description = helmDocsPrefixRemover.ReplaceAllString(description, "")
			}

			if err := handleSchemaRefs(&keyNodeSchema, valuesPath); err != nil {
				return nil, fmt.Errorf("error resolving $ref for key %s: %w", keyNode.Value, err)
			}

			if keyNodeSchema.ConstFromValue {
				if keyNodeSchema.constWasSet {
					return nil, fmt.Errorf("error validating schema of key %s: const and const-from-value cannot be used together", keyNode.Value)
				}

				decodedValue, err := decodeNodeValue(valueNode)
				if err != nil {
					return nil, fmt.Errorf("error decoding value for const-from-value on key %s: %w", keyNode.Value, err)
				}

				keyNodeSchema.Const = decodedValue
				keyNodeSchema.constWasSet = true
			}

			if keyNodeSchema.HasData {
				if keyNodeSchema.Ref == "" {
					FixRequiredProperties(&keyNodeSchema)
				}
				if err := keyNodeSchema.Validate(); err != nil {
					return nil, fmt.Errorf("error validating schema of key %s: %w", keyNode.Value, err)
				}
			} else if !skipAutoGeneration.Type {
				nodeType, err := typeFromTag(valueNode.Tag)
				if err != nil {
					return nil, fmt.Errorf("error inferring type for key %s: %w", keyNode.Value, err)
				}
				keyNodeSchema.Type = nodeType
			}

			// Add key to required array of parent. This must run even when $ref is
			// set so that an explicit `required: true` on a $ref'd key is honored
			// (issue #131). The auto-required branch (!keyNodeSchema.HasData) never
			// fires for $ref keys because Ref != "" implies HasData == true.
			if keyNodeSchema.Required.Bool || (len(keyNodeSchema.Required.Strings) == 0 && !skipAutoGeneration.Required && !keyNodeSchema.HasData) {
				if !slices.Contains(*parentRequiredProperties, keyNode.Value) {
					*parentRequiredProperties = append(*parentRequiredProperties, keyNode.Value)
				}
			}

			// only validate or default if $ref is not set
			if keyNodeSchema.Ref == "" {

				if !skipAutoGeneration.AdditionalProperties && valueNode.Kind == yaml.MappingNode && len(valueNode.Content) > 0 &&
					(!keyNodeSchema.HasData || keyNodeSchema.AdditionalProperties == nil) {
					keyNodeSchema.AdditionalProperties = new(bool)
				}

				// If no title was set, use the key value
				if keyNodeSchema.Title == "" && !skipAutoGeneration.Title {
					keyNodeSchema.Title = keyNode.Value
				}

				// If no description was set, use the rest of the comment as description
				if keyNodeSchema.Description == "" && !skipAutoGeneration.Description {
					keyNodeSchema.Description = description
				}

				// If no default value was set, use the values node value as default
				if !skipAutoGeneration.Default && keyNodeSchema.Default == nil && valueNode.Kind == yaml.ScalarNode {
					decodedValue, err := decodeNodeValue(valueNode)
					if err != nil {
						return nil, fmt.Errorf("error decoding default for key %s: %w", keyNode.Value, err)
					}
					if decodedValue != nil {
						var decodedType string
						switch decodedValue.(type) {
						case bool:
							decodedType = "boolean"
						case int, int64, uint64:
							decodedType = "integer"
						case float64:
							decodedType = "number"
						case string:
							decodedType = "string"
						}
						acceptsDecoded := slices.Contains(keyNodeSchema.Type, decodedType) ||
							(decodedType == "integer" && slices.Contains(keyNodeSchema.Type, "number"))
						if valueNode.Tag == timestampTag || (!acceptsDecoded && slices.Contains(keyNodeSchema.Type, "string")) {
							decodedValue = valueNode.Value
						}
						keyNodeSchema.Default = decodedValue
					}
				}

				// If the value is another map and no properties are set, get them from default values
				if valueNode.Kind == yaml.MappingNode && keyNodeSchema.Properties == nil {
					keyNodeSchema.Properties = make(map[string]*Schema)

					generatedSchema, err := YamlToSchema(
						valuesPath,
						valueNode,
						keepFullComment,
						helmDocsCompatibilityMode,
						dontRemoveHelmDocsPrefix,
						dontAddGlobal,
						skipAutoGeneration,
						&keyNodeSchema.Required.Strings,
					)
					if err != nil {
						return nil, err
					}
					generatedProperties := generatedSchema.Properties

					// Process each property
					propertyContent, err := expandedMappingContent(valueNode)
					if err != nil {
						return nil, err
					}
					for i := 0; i < len(propertyContent); i += 2 {
						propKeyNode := propertyContent[i]

						// Check if this specific property matches any pattern
						skipProperty := false
						for pattern := range keyNodeSchema.PatternProperties {
							matched, err := regexp.MatchString(pattern, propKeyNode.Value)
							if err != nil {
								return nil, fmt.Errorf("invalid pattern '%s' in patternProperties: %w", pattern, err)
							}
							if matched {
								skipProperty = true
								break
							}
						}

						// Only add schema for non-skipped properties
						if !skipProperty {
							if prop, exists := generatedProperties[propKeyNode.Value]; exists {
								keyNodeSchema.Properties[propKeyNode.Value] = prop
							}
						}
					}
				} else if valueNode.Kind == yaml.SequenceNode && keyNodeSchema.Items == nil {
					// If the value is a sequence, but no items are predefined
					seqSchema, err := inferSequenceItemsSchema(valuesPath, valueNode, keyNode.Value, keepFullComment, helmDocsCompatibilityMode, dontRemoveHelmDocsPrefix, dontAddGlobal, skipAutoGeneration)
					if err != nil {
						return nil, err
					}
					keyNodeSchema.Items = seqSchema

					// Because the `required` field isn't valid jsonschema (but just a helper boolean)
					// we must convert them to valid requiredProperties fields
					FixRequiredProperties(&keyNodeSchema)
				}
			}

			if schema.Properties == nil {
				schema.Properties = make(map[string]*Schema)
			}
			schema.Properties[keyNode.Value] = &keyNodeSchema
		}
	}

	return schema, nil
}

// inferSequenceItemsSchema infers an items schema from the item nodes of a YAML sequence.
// Aliases are resolved and nested sequences are inferred recursively.
func inferSequenceItemsSchema(
	valuesPath string,
	sequenceNode *yaml.Node,
	keyName string,
	keepFullComment bool,
	helmDocsCompatibilityMode bool,
	dontRemoveHelmDocsPrefix bool,
	dontAddGlobal bool,
	skipAutoGeneration *SkipAutoGenerationConfig,
) (*Schema, error) {
	seqSchema := NewSchema("")

	for _, itemNode := range sequenceNode.Content {
		if itemNode.Kind == yaml.AliasNode {
			itemNode = itemNode.Alias
		}

		switch itemNode.Kind {
		case yaml.ScalarNode:
			itemNodeType, err := typeFromTag(itemNode.Tag)
			if err != nil {
				return nil, fmt.Errorf("error inferring type for array item: %w", err)
			}
			seqSchema.AnyOf = append(seqSchema.AnyOf, NewSchema(itemNodeType[0]))
		case yaml.SequenceNode:
			nestedItemsSchema, err := inferSequenceItemsSchema(valuesPath, itemNode, keyName, keepFullComment, helmDocsCompatibilityMode, dontRemoveHelmDocsPrefix, dontAddGlobal, skipAutoGeneration)
			if err != nil {
				return nil, err
			}
			itemSchema := NewSchema("array")
			itemSchema.Items = nestedItemsSchema
			seqSchema.AnyOf = append(seqSchema.AnyOf, itemSchema)
		default:
			itemRequiredProperties := []string{}
			itemSchema, err := YamlToSchema(valuesPath, itemNode, keepFullComment, helmDocsCompatibilityMode, dontRemoveHelmDocsPrefix, dontAddGlobal, skipAutoGeneration, &itemRequiredProperties)
			if err != nil {
				return nil, err
			}

			itemSchema.Required.Strings = append(itemSchema.Required.Strings, itemRequiredProperties...)

			if !skipAutoGeneration.AdditionalProperties && itemNode.Kind == yaml.MappingNode && len(itemNode.Content) > 0 && (!itemSchema.HasData || itemSchema.AdditionalProperties == nil) {
				itemSchema.AdditionalProperties = new(bool)
			}

			seqSchema.AnyOf = append(seqSchema.AnyOf, itemSchema)
		}
	}

	seen := make(map[string]bool)
	unique := make([]*Schema, 0, len(seqSchema.AnyOf))
	for _, itemSchema := range seqSchema.AnyOf {
		serialized, err := json.Marshal(itemSchema)
		if err != nil {
			return nil, fmt.Errorf("error serializing inferred array item for key %s: %w", keyName, err)
		}
		if !seen[string(serialized)] {
			seen[string(serialized)] = true
			unique = append(unique, itemSchema)
		}
	}
	seqSchema.AnyOf = unique

	return seqSchema, nil
}

func helmDocsTypeToSchemaType(helmDocsType string) (StringOrArrayOfString, error) {
	trimmedType := strings.TrimSpace(helmDocsType)

	var schemaTypes StringOrArrayOfString
	for _, valueType := range strings.Split(trimmedType, ",") {
		valueType = strings.TrimSpace(valueType)
		schemaType, err := helmDocsSingleTypeToSchemaType(valueType)
		if err != nil {
			return nil, err
		}
		schemaTypes = append(schemaTypes, schemaType)
	}

	return schemaTypes, schemaTypes.Validate()
}

func helmDocsSingleTypeToSchemaType(helmDocsType string) (string, error) {
	switch helmDocsType {
	case "int":
		return "integer", nil
	case "bool":
		return "boolean", nil
	case "float":
		return "number", nil
	case "list":
		return "array", nil
	case "map":
		return "object", nil
	case "tpl":
		return "string", nil
	case "string", "object":
		return helmDocsType, nil
	default:
		err := ValidateType(helmDocsType)
		if err == nil {
			return helmDocsType, err
		} else {
			return "", fmt.Errorf("cant translate helm-docs type (%s) to helm-schema type", helmDocsType)
		}
	}
}

// decodeNodeValue converts a yaml.Node into a plain Go value suitable for JSON Schema keywords.
// Aliases are expanded by yaml.v3 during Decode.
func decodeNodeValue(node *yaml.Node) (interface{}, error) {
	var value interface{}
	if err := node.Decode(&value); err != nil {
		return nil, err
	}

	return value, nil
}

// handleSchemaRefs processes and resolves JSON Schema references ($ref) within an
// annotation schema, including nested schema-bearing keywords.
// It handles both direct schema references and references within patternProperties.
// For each reference:
// - If it's a relative file path, it attempts to load and parse the referenced schema
// - If it includes a JSON pointer (#/path/to/schema), it extracts the specific schema section
// - The resolved schema replaces the original reference
//
// Parameters:
//   - schema: Pointer to the Schema object containing the references to resolve
//   - valuesPath: Path to the current values file, used for resolving relative paths
//
// Returns:
//   - An error if the reference cannot be resolved, or nil on success
func handleSchemaRefs(schema *Schema, valuesPath string) error {
	if schema == nil {
		return nil
	}
	// Nested schemas are resolved before the schema's own $ref so that content
	// loaded from referenced files is never traversed, which prevents loops
	// between files that reference each other.
	if err := handleNestedSchemaRefs(schema, valuesPath); err != nil {
		return err
	}

	// Handle main schema $ref
	if isLocalFileRef(schema.Ref) {
		fileRef, jsonPointer, hasJSONPointer := strings.Cut(schema.Ref, "#")

		relFilePath, err := util.IsRelativeFile(valuesPath, fileRef)
		if err != nil {
			return fmt.Errorf("failed to resolve local $ref %q from %s: %w", schema.Ref, valuesPath, err)
		}

		var relSchema Schema
		file, err := os.Open(relFilePath)
		if err != nil {
			return fmt.Errorf("failed to open referenced schema file %s: %w", relFilePath, err)
		}
		defer file.Close()

		byteValue, err := io.ReadAll(file)
		if err != nil {
			return fmt.Errorf("failed to read referenced schema file %s: %w", relFilePath, err)
		}

		if hasJSONPointer && jsonPointer != "" {
			// Found json-pointer
			var obj interface{}
			if err := json.Unmarshal(byteValue, &obj); err != nil {
				return fmt.Errorf("failed to unmarshal JSON from %s: %w", relFilePath, err)
			}
			jsonPointerResultRaw, err := jsonpointer.Get(obj, jsonPointer)
			if err != nil {
				return fmt.Errorf("failed to resolve JSON pointer %s in %s: %w", jsonPointer, relFilePath, err)
			}
			if strings.HasPrefix(jsonPointer, "/definitions/") || strings.HasPrefix(jsonPointer, "/$defs/") {
				var fullSchema Schema
				if err := json.Unmarshal(byteValue, &fullSchema); err != nil {
					return fmt.Errorf("failed to unmarshal schema from %s: %w", relFilePath, err)
				}
				fullSchema.Ref = "#" + strings.Replace(jsonPointer, "/$defs/", "/definitions/", 1)
				bundled := fullSchema.WithDefinitionPrefix(filepath.ToSlash(filepath.Clean(fileRef)))
				schema.Definitions = bundled.Definitions
				schema.Ref = bundled.Ref
				schema.HasData = true
				return nil
			}
			jsonPointerResultMarshaled, err := json.Marshal(jsonPointerResultRaw)
			if err != nil {
				return fmt.Errorf("failed to marshal JSON pointer result from %s: %w", relFilePath, err)
			}
			if err := json.Unmarshal(jsonPointerResultMarshaled, &relSchema); err != nil {
				return fmt.Errorf("failed to unmarshal JSON pointer result from %s: %w", relFilePath, err)
			}
		} else {
			// No json-pointer
			if err := json.Unmarshal(byteValue, &relSchema); err != nil {
				return fmt.Errorf("failed to unmarshal schema from %s: %w", relFilePath, err)
			}
		}
		relSchema = *relSchema.WithDefinitionPrefix(filepath.ToSlash(filepath.Clean(fileRef)))
		*schema = relSchema
		schema.HasData = true
	}

	return nil
}

// handleNestedSchemaRefs resolves local $refs in the subschemas of an annotation
// schema. Values of non-schema keywords such as default, examples, or enum are
// user data and are not inspected.
func handleNestedSchemaRefs(schema *Schema, valuesPath string) error {
	for _, keyword := range []struct {
		name    string
		schemas map[string]*Schema
	}{
		{"properties", schema.Properties},
		{"patternProperties", schema.PatternProperties},
		{"definitions", schema.Definitions},
	} {
		for _, name := range slices.Sorted(maps.Keys(keyword.schemas)) {
			if err := handleSchemaRefs(keyword.schemas[name], valuesPath); err != nil {
				return fmt.Errorf("failed to resolve $ref in %s[%s]: %w", keyword.name, name, err)
			}
		}
	}

	for _, keyword := range []struct {
		name    string
		schemas []*Schema
	}{
		{"allOf", schema.AllOf},
		{"anyOf", schema.AnyOf},
		{"oneOf", schema.OneOf},
	} {
		for i, subSchema := range keyword.schemas {
			if err := handleSchemaRefs(subSchema, valuesPath); err != nil {
				return fmt.Errorf("failed to resolve $ref in %s[%d]: %w", keyword.name, i, err)
			}
		}
	}

	for _, keyword := range []struct {
		name   string
		schema *Schema
	}{
		{"items", schema.Items},
		{"contains", schema.Contains},
		{"propertyNames", schema.PropertyNames},
		{"if", schema.If},
		{"then", schema.Then},
		{"else", schema.Else},
		{"not", schema.Not},
	} {
		if err := handleSchemaRefs(keyword.schema, valuesPath); err != nil {
			return fmt.Errorf("failed to resolve $ref in %s: %w", keyword.name, err)
		}
	}

	var err error
	if schema.AdditionalProperties, err = handleRawSchemaRefs(schema.AdditionalProperties, valuesPath); err != nil {
		return fmt.Errorf("failed to resolve $ref in additionalProperties: %w", err)
	}
	if schema.AdditionalItems, err = handleRawSchemaRefs(schema.AdditionalItems, valuesPath); err != nil {
		return fmt.Errorf("failed to resolve $ref in additionalItems: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Dependencies)) {
		if schema.Dependencies[name], err = handleRawSchemaRefs(schema.Dependencies[name], valuesPath); err != nil {
			return fmt.Errorf("failed to resolve $ref in dependencies[%s]: %w", name, err)
		}
	}
	return nil
}

// handleRawSchemaRefs resolves local $refs in a keyword value that may be a
// boolean, a typed schema, or a schema decoded as a generic map. Generic maps
// are only converted to a Schema when they contain a local file reference.
func handleRawSchemaRefs(value interface{}, valuesPath string) (interface{}, error) {
	switch v := value.(type) {
	case *Schema:
		return v, handleSchemaRefs(v, valuesPath)
	case Schema:
		err := handleSchemaRefs(&v, valuesPath)
		return v, err
	case map[string]interface{}:
		hasLocalRef := false
		copySchemaValue(v, func(ref string) string {
			hasLocalRef = hasLocalRef || isLocalFileRef(ref)
			return ref
		})
		if !hasLocalRef {
			return v, nil
		}
		encoded, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		var converted Schema
		if err := json.Unmarshal(encoded, &converted); err != nil {
			return nil, err
		}
		return &converted, handleSchemaRefs(&converted, valuesPath)
	}
	return value, nil
}

// isLocalFileRef reports whether ref points to a relative local file, as
// opposed to an internal pointer, an absolute path, or a URL.
func isLocalFileRef(ref string) bool {
	fileRef, _, _ := strings.Cut(ref, "#")
	return fileRef != "" && !filepath.IsAbs(fileRef) && !isRemoteSchemaRef(fileRef)
}

// isRemoteSchemaRef reports whether ref names a URL instead of a local file.
func isRemoteSchemaRef(ref string) bool {
	parsed, err := url.Parse(ref)
	return err == nil && (parsed.Scheme != "" || parsed.Host != "")
}

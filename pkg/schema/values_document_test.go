package schema

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func runValuesWorker(t *testing.T, files map[string]string, valueFileNames []string, validate bool) Result {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 1.0.0\n"), 0o644))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o644))
	}
	queue := make(chan string, 1)
	results := make(chan Result, 1)
	queue <- filepath.Join(root, "Chart.yaml")
	close(queue)
	Worker(WorkerOptions{
		ValueFileNames:           valueFileNames,
		ValidateValues:           validate,
		SkipAutoGenerationConfig: &SkipAutoGenerationConfig{},
		OutFile:                  "values.schema.json",
	}, queue, results)
	return <-results
}

func TestYamlToSchemaPreservesLargeIntegersInNestedSchemas(t *testing.T) {
	input := `# @schema
# const-from-value: true
# @schema
id: 9007199254740993
nested:
  # @schema
  # const-from-value: true
  # @schema
  id: 9007199254740993
`
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(input), &node))
	generated, err := YamlToSchema("", &node, false, false, false, true, nil, nil)
	require.NoError(t, err)

	output, err := generated.ToJson()
	require.NoError(t, err)
	assert.Equal(t, 4, strings.Count(string(output), "9007199254740993"), string(output))
	assert.NotContains(t, string(output), "9007199254740992")
}

func TestYamlToSchemaInfersNestedAndAliasedArrayItems(t *testing.T) {
	input := "matrix: [[1, 2], [3, 4]]\nfirst: &x 7\nlist: [*x]\nobjects: &o {a: 1}\nrefs: [*o]\n"
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(input), &node))
	generated, err := YamlToSchema("", &node, false, false, false, true, nil, nil)
	require.NoError(t, err)

	matrixItems := generated.Properties["matrix"].Items
	require.Len(t, matrixItems.AnyOf, 1)
	assert.Equal(t, StringOrArrayOfString{"array"}, matrixItems.AnyOf[0].Type)
	require.Len(t, matrixItems.AnyOf[0].Items.AnyOf, 1)
	assert.Equal(t, StringOrArrayOfString{"integer"}, matrixItems.AnyOf[0].Items.AnyOf[0].Type)

	listItems := generated.Properties["list"].Items
	require.Len(t, listItems.AnyOf, 1)
	assert.Equal(t, StringOrArrayOfString{"integer"}, listItems.AnyOf[0].Type)

	refItems := generated.Properties["refs"].Items
	require.Len(t, refItems.AnyOf, 1)
	assert.Equal(t, StringOrArrayOfString{"object"}, refItems.AnyOf[0].Type)
	assert.Contains(t, refItems.AnyOf[0].Properties, "a")
}

func TestWorkerResolvesMergeKeysBeforeMergingFiles(t *testing.T) {
	result := runValuesWorker(t, map[string]string{
		"values.yaml":   "svc:\n  # Service port\n  port: 80\n  host: example.org\n",
		"override.yaml": "defaults: &d {port: 443}\nsvc: {<<: *d}\n",
	}, []string{"values.yaml", "override.yaml"}, true)
	require.Empty(t, result.Errors)

	svc := result.Schema.Properties["svc"]
	require.NotNil(t, svc)
	assert.Equal(t, 443, svc.Properties["port"].Default)
	assert.Equal(t, "Service port", svc.Properties["port"].Description)
	assert.Equal(t, "example.org", svc.Properties["host"].Default)
	assert.NotContains(t, svc.Properties, "<<")

	values := result.Values.(map[string]any)
	assert.Equal(t, map[string]any{"port": 443, "host": "example.org"}, values["svc"])
}

func TestWorkerRejectsInvalidValuesFiles(t *testing.T) {
	for _, test := range []struct {
		name, content string
		messages      []string
	}{
		{"duplicate nested key", "a:\n  b: 1\n  b: 2\n", []string{"bad.yaml", "line 3", `mapping key "b" already defined at line 2`}},
		{"duplicate top-level key", "a: 1\na: 2\n", []string{"bad.yaml", "line 2"}},
		{"additional document", "a: 1\n---\nb: 2\n", []string{"bad.yaml", "additional YAML document at line 2"}},
		{"sequence root", "- a\n", []string{"bad.yaml", "must contain a mapping at the root, found sequence at line 1, column 1"}},
		{"scalar root", "hello\n", []string{"bad.yaml", "found scalar at line 1, column 1"}},
		{"syntax error", "a: [1\n", []string{"bad.yaml", "invalid YAML"}},
		{"recursive alias", "a: &x\n  b: *x\n", []string{"bad.yaml", "contains itself"}},
		{"recursive alias in sequence", "a: &x [*x]\n", []string{"bad.yaml", "contains itself"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := runValuesWorker(t, map[string]string{
				"values.yaml": "a: {}\n",
				"bad.yaml":    test.content,
			}, []string{"values.yaml", "bad.yaml"}, false)
			require.Len(t, result.Errors, 1)
			for _, message := range test.messages {
				assert.ErrorContains(t, result.Errors[0], message)
			}
		})
	}
}

func TestWorkerAcceptsEmptyDocumentsAndOverridesAcrossFiles(t *testing.T) {
	for _, content := range []string{"", "# comment only\n", "null\n", "~\n", "---\n", "a: 2\n---\n"} {
		result := runValuesWorker(t, map[string]string{
			"values.yaml":   "a: 1\nnested: null\n",
			"override.yaml": content,
		}, []string{"values.yaml", "override.yaml"}, true)
		require.Empty(t, result.Errors, "content %q", content)
		values := result.Values.(map[string]any)
		assert.Contains(t, values, "nested", "content %q", content)
		assert.Nil(t, values["nested"], "content %q", content)
	}
}

func TestParseValuesDocumentResolvesRecursiveMergeError(t *testing.T) {
	_, err := parseValuesDocument("values.yaml", []byte("a: &x\n  <<: *x\n"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "values.yaml")
}

func TestWorkerValuesOnlyCollectedWhenValidating(t *testing.T) {
	files := map[string]string{"values.yaml": "a: 1\nwhen: 2024-01-02\n"}
	assert.Nil(t, runValuesWorker(t, files, []string{"values.yaml"}, false).Values)

	result := runValuesWorker(t, files, []string{"values.yaml"}, true)
	require.Empty(t, result.Errors)
	assert.Equal(t, map[string]any{"a": 1, "when": "2024-01-02"}, result.Values)
}

func TestHandleSchemaRefsLocalFiles(t *testing.T) {
	root := t.TempDir()
	valuesPath := filepath.Join(root, "values.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(root, "port.json"), []byte(`{"type": "integer", "minimum": 1}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "defs.json"), []byte(`{"properties": {"name": {"type": "string"}}}`), 0o644))

	whole := &Schema{Ref: "port.json"}
	require.NoError(t, handleSchemaRefs(whole, valuesPath))
	assert.Equal(t, StringOrArrayOfString{"integer"}, whole.Type)

	pointer := &Schema{Ref: "defs.json#/properties/name"}
	require.NoError(t, handleSchemaRefs(pointer, valuesPath))
	assert.Equal(t, StringOrArrayOfString{"string"}, pointer.Type)

	for _, ref := range []string{"#/definitions/internal", "https://example.com/schema.json", "https://example.com/schema.json#/definitions/x"} {
		external := &Schema{Ref: ref}
		require.NoError(t, handleSchemaRefs(external, valuesPath), ref)
		assert.Equal(t, ref, external.Ref)
	}

	missing := &Schema{Ref: "missing-file.json"}
	err := handleSchemaRefs(missing, valuesPath)
	require.Error(t, err)
	assert.ErrorContains(t, err, `failed to resolve local $ref "missing-file.json"`)
	assert.ErrorContains(t, err, "missing-file.json: no such file or directory")

	missingPointer := &Schema{Ref: "missing-file.json#/definitions/x"}
	assert.ErrorContains(t, handleSchemaRefs(missingPointer, valuesPath), "missing-file.json")
}

func generateSchemaFromValuesFile(t *testing.T, root, values string) (*Schema, error) {
	t.Helper()
	valuesPath := filepath.Join(root, "values.yaml")
	require.NoError(t, os.WriteFile(valuesPath, []byte(values), 0o644))
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(values), &node))
	return YamlToSchema(valuesPath, &node, false, false, false, true, nil, nil)
}

func TestYamlToSchemaRejectsMissingNestedLocalRefs(t *testing.T) {
	for _, test := range []struct {
		name, values, keyword string
	}{
		{"items", "# @schema\n# items:\n#   $ref: missing.json\n# @schema\nlist: []\n", "items"},
		{"properties", "# @schema\n# properties:\n#   a:\n#     $ref: missing.json\n# @schema\nobj: {}\n", "properties[a]"},
		{"anyOf", "# @schema\n# anyOf:\n#   - type: string\n#   - $ref: missing.json\n# @schema\nvalue: x\n", "anyOf[1]"},
		{"not", "# @schema\n# not:\n#   $ref: missing.json\n# @schema\nvalue: x\n", "not"},
		{"definitions", "# @schema\n# definitions:\n#   port:\n#     $ref: missing.json\n# @schema\nvalue: x\n", "definitions[port]"},
		{"additionalProperties", "# @schema\n# type: object\n# additionalProperties:\n#   $ref: missing.json\n# @schema\nobj: {}\n", "additionalProperties"},
		{"nested items", "# @schema\n# items:\n#   items:\n#     $ref: missing.json\n# @schema\nlist: []\n", "items"},
		{"root annotation", "# @schema.root\n# properties:\n#   a:\n#     $ref: missing.json\n# @schema.root\na: 1\n", "properties[a]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := generateSchemaFromValuesFile(t, t.TempDir(), test.values)
			require.Error(t, err)
			assert.ErrorContains(t, err, "failed to resolve $ref in "+test.keyword)
			assert.ErrorContains(t, err, `failed to resolve local $ref "missing.json"`)
		})
	}
}

func TestYamlToSchemaResolvesNestedLocalRefs(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "item.json"), []byte(`{"type": "string", "minLength": 2}`), 0o644))
	values := `# @schema
# type: array
# items:
#   $ref: item.json
# @schema
list: []
# @schema
# type: object
# additionalProperties:
#   $ref: item.json
# @schema
labels: {}
# @schema
# anyOf:
#   - $ref: "#/definitions/internal"
#   - $ref: https://example.com/schema.json
#   - $ref: item.json
# default:
#   $ref: missing.json
# @schema
value: ab
`
	generated, err := generateSchemaFromValuesFile(t, root, values)
	require.NoError(t, err)

	items := generated.Properties["list"].Items
	assert.Equal(t, StringOrArrayOfString{"string"}, items.Type)
	assert.Empty(t, items.Ref)

	additional, ok := generated.Properties["labels"].AdditionalProperties.(*Schema)
	require.True(t, ok, "additionalProperties must be resolved to a schema")
	assert.Equal(t, StringOrArrayOfString{"string"}, additional.Type)

	value := generated.Properties["value"]
	require.Len(t, value.AnyOf, 3)
	assert.Equal(t, "#/definitions/internal", value.AnyOf[0].Ref)
	assert.Equal(t, "https://example.com/schema.json", value.AnyOf[1].Ref)
	assert.Equal(t, StringOrArrayOfString{"string"}, value.AnyOf[2].Type)
	assert.Equal(t, map[string]interface{}{"$ref": "missing.json"}, value.Default, "default is user data and must not be resolved")
}

func TestHandleSchemaRefsDoesNotFollowRefsInsideReferencedFiles(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.json"), []byte(`{"type": "object", "properties": {"b": {"$ref": "b.json"}}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "b.json"), []byte(`{"type": "object", "properties": {"a": {"$ref": "a.json"}}}`), 0o644))

	loaded := &Schema{Ref: "a.json"}
	require.NoError(t, handleSchemaRefs(loaded, filepath.Join(root, "values.yaml")))
	assert.Equal(t, "b.json", loaded.Properties["b"].Ref)
}

func TestYamlToSchemaLeavesEmptyMapsOpen(t *testing.T) {
	values := `affinity: {}
image:
  repository: nginx
emptyItems: [{}]
filledItems: [{name: a}]
# @schema
# additionalProperties: false
# @schema
locked: {}
# @schema
# additionalProperties: true
# @schema
open:
  key: value
`
	generated, err := generateSchemaFromValuesFile(t, t.TempDir(), values)
	require.NoError(t, err)

	additionalProperties := func(schema *Schema) string {
		t.Helper()
		if schema.AdditionalProperties == nil {
			return "unset"
		}
		output, err := json.Marshal(schema.AdditionalProperties)
		require.NoError(t, err)
		return string(output)
	}

	affinity := generated.Properties["affinity"]
	assert.Equal(t, StringOrArrayOfString{"object"}, affinity.Type)
	assert.Equal(t, "unset", additionalProperties(affinity))
	assert.Equal(t, "false", additionalProperties(generated.Properties["image"]))

	emptyItems := generated.Properties["emptyItems"].Items
	require.Len(t, emptyItems.AnyOf, 1)
	assert.Equal(t, StringOrArrayOfString{"object"}, emptyItems.AnyOf[0].Type)
	assert.Equal(t, "unset", additionalProperties(emptyItems.AnyOf[0]))

	filledItems := generated.Properties["filledItems"].Items
	require.Len(t, filledItems.AnyOf, 1)
	assert.Equal(t, "false", additionalProperties(filledItems.AnyOf[0]))

	assert.Equal(t, "false", additionalProperties(generated.Properties["locked"]))
	assert.Equal(t, "true", additionalProperties(generated.Properties["open"]))
}

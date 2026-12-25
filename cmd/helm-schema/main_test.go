package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dadav/helm-schema/pkg/schema"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stringOrArray []string

func (s *stringOrArray) UnmarshalJSON(value []byte) error {
	if len(value) == 0 {
		return nil
	}
	if value[0] == '"' {
		var single string
		if err := json.Unmarshal(value, &single); err != nil {
			return err
		}
		*s = []string{single}
		return nil
	}
	var multi []string
	if err := json.Unmarshal(value, &multi); err != nil {
		return err
	}
	*s = multi
	return nil
}

type schemaDoc struct {
	Properties map[string]schemaProperty `json:"properties"`
}

type schemaProperty struct {
	Type       stringOrArray             `json:"type"`
	Properties map[string]schemaProperty `json:"properties"`
}

func writeTestFile(t *testing.T, root, relativePath, content string) {
	t.Helper()

	path := filepath.Join(root, relativePath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

type testArchiveFile struct {
	name    string
	content string
}

func writeTestChartArchive(t *testing.T, path string, files []testArchiveFile) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	archiveFile, err := os.Create(path)
	require.NoError(t, err)

	gzipWriter := gzip.NewWriter(archiveFile)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, file := range files {
		header := &tar.Header{
			Name: file.name,
			Mode: 0o644,
			Size: int64(len(file.content)),
		}
		require.NoError(t, tarWriter.WriteHeader(header))
		_, err = tarWriter.Write([]byte(file.content))
		require.NoError(t, err)
	}
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	require.NoError(t, archiveFile.Close())
}

func TestExec_ConditionPatchingAndRootConditions(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("dep/Chart.yaml", `
apiVersion: v2
name: dep
version: 1.0.0
`)
	writeFile("dep/values.yaml", `
key: value
`)

	writeFile("dep2/Chart.yaml", `
apiVersion: v2
name: dep2
version: 1.0.0
`)
	writeFile("dep2/values.yaml", `
key: value
`)

	writeFile("parent1/Chart.yaml", `
apiVersion: v2
name: parent1
version: 1.0.0
dependencies:
  - name: dep
    version: 1.0.0
    condition: dep.enabled
  - name: dep2
    version: 1.0.0
    condition: dep2
`)
	writeFile("parent1/values.yaml", `
root: value
`)

	writeFile("parent2/Chart.yaml", `
apiVersion: v2
name: parent2
version: 1.0.0
dependencies:
  - name: dep
    version: 1.0.0
    condition: dep.extra.flag
`)
	writeFile("parent2/values.yaml", `
root: value
`)

	viper.Reset()
	viper.Set("chart-search-root", tmpDir)
	viper.Set("dry-run", false)
	viper.Set("no-dependencies", false)
	viper.Set("add-schema-reference", false)
	viper.Set("keep-full-comment", false)
	viper.Set("helm-docs-compatibility-mode", false)
	viper.Set("uncomment", false)
	viper.Set("output-file", "values.schema.json")
	viper.Set("dont-strip-helm-docs-prefix", false)
	viper.Set("append-newline", false)
	viper.Set("dependencies-filter", []string{})
	viper.Set("dont-add-global", true)
	viper.Set("skip-dependencies-schema-validation", false)
	viper.Set("allow-circular-dependencies", false)
	viper.Set("annotate", false)
	viper.Set("keep-existing-dep-schemas", false)
	viper.Set("value-files", []string{"values.yaml"})
	viper.Set("skip-auto-generation", []string{})
	viper.Set("log-level", "info")

	err := exec(nil, nil)
	assert.NoError(t, err)

	depSchemaPath := filepath.Join(tmpDir, "dep", "values.schema.json")
	depSchemaBytes, err := os.ReadFile(depSchemaPath)
	assert.NoError(t, err)

	var depSchema schemaDoc
	err = json.Unmarshal(depSchemaBytes, &depSchema)
	assert.NoError(t, err)

	enabledProp, ok := depSchema.Properties["enabled"]
	assert.True(t, ok)
	assert.Contains(t, []string(enabledProp.Type), "boolean")

	extraProp, ok := depSchema.Properties["extra"]
	assert.True(t, ok)
	flagProp, ok := extraProp.Properties["flag"]
	assert.True(t, ok)
	assert.Contains(t, []string(flagProp.Type), "boolean")

	parent1SchemaPath := filepath.Join(tmpDir, "parent1", "values.schema.json")
	parent1SchemaBytes, err := os.ReadFile(parent1SchemaPath)
	assert.NoError(t, err)

	var parent1Schema schemaDoc
	err = json.Unmarshal(parent1SchemaBytes, &parent1Schema)
	assert.NoError(t, err)

	dep2Prop, ok := parent1Schema.Properties["dep2"]
	assert.True(t, ok)
	assert.Contains(t, []string(dep2Prop.Type), "object")
	assert.Contains(t, []string(dep2Prop.Type), "boolean")
}

func TestExec_DependencyFilterSkipsConditionPatching(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("dep/Chart.yaml", `
apiVersion: v2
name: dep
version: 1.0.0
`)
	writeFile("dep/values.yaml", `
key: value
`)

	writeFile("dep2/Chart.yaml", `
apiVersion: v2
name: dep2
version: 1.0.0
`)
	writeFile("dep2/values.yaml", `
key: value
`)

	writeFile("Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dep
    version: 1.0.0
    condition: dep.enabled
  - name: dep2
    version: 1.0.0
    condition: dep2.flag
`)
	writeFile("values.yaml", `
root: value
`)

	viper.Reset()
	viper.Set("chart-search-root", tmpDir)
	viper.Set("dry-run", false)
	viper.Set("no-dependencies", false)
	viper.Set("add-schema-reference", false)
	viper.Set("keep-full-comment", false)
	viper.Set("helm-docs-compatibility-mode", false)
	viper.Set("uncomment", false)
	viper.Set("output-file", "values.schema.json")
	viper.Set("dont-strip-helm-docs-prefix", false)
	viper.Set("append-newline", false)
	viper.Set("dependencies-filter", []string{"dep"})
	viper.Set("dont-add-global", true)
	viper.Set("skip-dependencies-schema-validation", false)
	viper.Set("allow-circular-dependencies", false)
	viper.Set("annotate", false)
	viper.Set("keep-existing-dep-schemas", false)
	viper.Set("value-files", []string{"values.yaml"})
	viper.Set("skip-auto-generation", []string{})
	viper.Set("log-level", "info")

	err := exec(nil, nil)
	assert.NoError(t, err)

	parentSchemaPath := filepath.Join(tmpDir, "values.schema.json")
	parentSchemaBytes, err := os.ReadFile(parentSchemaPath)
	assert.NoError(t, err)

	var parentSchema schemaDoc
	err = json.Unmarshal(parentSchemaBytes, &parentSchema)
	assert.NoError(t, err)

	_, hasDep := parentSchema.Properties["dep"]
	_, hasDep2 := parentSchema.Properties["dep2"]
	assert.True(t, hasDep)
	assert.False(t, hasDep2)

	depSchemaPath := filepath.Join(tmpDir, "dep", "values.schema.json")
	depSchemaBytes, err := os.ReadFile(depSchemaPath)
	assert.NoError(t, err)

	var depSchema schemaDoc
	err = json.Unmarshal(depSchemaBytes, &depSchema)
	assert.NoError(t, err)

	enabledProp, ok := depSchema.Properties["enabled"]
	assert.True(t, ok)
	assert.Contains(t, []string(enabledProp.Type), "boolean")

	dep2SchemaPath := filepath.Join(tmpDir, "dep2", "values.schema.json")
	_, err = os.Stat(dep2SchemaPath)
	assert.True(t, os.IsNotExist(err))
}

func TestExec_DependencyAliasConditionPatching(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("dep/Chart.yaml", `
apiVersion: v2
name: dep
version: 1.0.0
`)
	writeFile("dep/values.yaml", `
key: value
`)

	writeFile("Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dep
    alias: depalias
    version: 1.0.0
    condition: depalias.enabled
`)
	writeFile("values.yaml", `
root: value
`)

	viper.Reset()
	viper.Set("chart-search-root", tmpDir)
	viper.Set("dry-run", false)
	viper.Set("no-dependencies", false)
	viper.Set("add-schema-reference", false)
	viper.Set("keep-full-comment", false)
	viper.Set("helm-docs-compatibility-mode", false)
	viper.Set("uncomment", false)
	viper.Set("output-file", "values.schema.json")
	viper.Set("dont-strip-helm-docs-prefix", false)
	viper.Set("append-newline", false)
	viper.Set("dependencies-filter", []string{})
	viper.Set("dont-add-global", true)
	viper.Set("skip-dependencies-schema-validation", false)
	viper.Set("allow-circular-dependencies", false)
	viper.Set("annotate", false)
	viper.Set("keep-existing-dep-schemas", false)
	viper.Set("value-files", []string{"values.yaml"})
	viper.Set("skip-auto-generation", []string{})
	viper.Set("log-level", "info")

	err := exec(nil, nil)
	assert.NoError(t, err)

	depSchemaPath := filepath.Join(tmpDir, "dep", "values.schema.json")
	depSchemaBytes, err := os.ReadFile(depSchemaPath)
	assert.NoError(t, err)

	var depSchema schemaDoc
	err = json.Unmarshal(depSchemaBytes, &depSchema)
	assert.NoError(t, err)

	enabledProp, ok := depSchema.Properties["enabled"]
	assert.True(t, ok)
	assert.Contains(t, []string(enabledProp.Type), "boolean")

	parentSchemaPath := filepath.Join(tmpDir, "values.schema.json")
	parentSchemaBytes, err := os.ReadFile(parentSchemaPath)
	assert.NoError(t, err)

	var parentSchema schemaDoc
	err = json.Unmarshal(parentSchemaBytes, &parentSchema)
	assert.NoError(t, err)

	_, ok = parentSchema.Properties["depalias"]
	assert.True(t, ok)
}

func TestExec_KeepExistingDepSchemasPreservesDependencySchema(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("dep/Chart.yaml", `
apiVersion: v2
name: dep
version: 1.0.0
`)
	writeFile("dep/values.yaml", `
port: 8080
`)
	preExistingDepSchema := `{
  "$schema": "http://json-schema.org/draft-07/schema#",
  "type": "object",
  "properties": {
    "port": {
      "type": "integer",
      "description": "The port to listen on",
      "minimum": 1,
      "maximum": 65535,
      "x-custom-annotation": "preserve-me"
    }
  },
  "required": ["port"]
}
`
	writeFile("dep/values.schema.json", preExistingDepSchema)

	writeFile("parent/Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dep
    version: 1.0.0
    repository: file://../dep
`)
	writeFile("parent/values.yaml", `
root: value
`)

	viper.Reset()
	viper.Set("chart-search-root", tmpDir)
	viper.Set("dry-run", false)
	viper.Set("no-dependencies", false)
	viper.Set("add-schema-reference", false)
	viper.Set("keep-full-comment", false)
	viper.Set("helm-docs-compatibility-mode", false)
	viper.Set("uncomment", false)
	viper.Set("output-file", "values.schema.json")
	viper.Set("dont-strip-helm-docs-prefix", false)
	viper.Set("append-newline", false)
	viper.Set("dependencies-filter", []string{})
	viper.Set("dont-add-global", true)
	viper.Set("skip-dependencies-schema-validation", false)
	viper.Set("allow-circular-dependencies", false)
	viper.Set("annotate", false)
	viper.Set("keep-existing-dep-schemas", true)
	viper.Set("value-files", []string{"values.yaml"})
	viper.Set("skip-auto-generation", []string{})
	viper.Set("log-level", "info")

	err := exec(nil, nil)
	assert.NoError(t, err)

	depSchemaPath := filepath.Join(tmpDir, "dep", "values.schema.json")
	depSchemaBytes, err := os.ReadFile(depSchemaPath)
	assert.NoError(t, err)
	assert.Equal(t, preExistingDepSchema, string(depSchemaBytes),
		"dependency's pre-existing values.schema.json must not be overwritten when --keep-existing-dep-schemas is set")

	parentSchemaPath := filepath.Join(tmpDir, "parent", "values.schema.json")
	parentSchemaBytes, err := os.ReadFile(parentSchemaPath)
	assert.NoError(t, err)

	var parentRaw map[string]any
	err = json.Unmarshal(parentSchemaBytes, &parentRaw)
	assert.NoError(t, err)

	props, _ := parentRaw["properties"].(map[string]any)
	depNode, ok := props["dep"].(map[string]any)
	assert.True(t, ok, "parent must nest dependency schema under dep key")
	depProps, _ := depNode["properties"].(map[string]any)
	portNode, ok := depProps["port"].(map[string]any)
	assert.True(t, ok, "parent must include port from merged dependency schema")
	assert.Equal(t, "preserve-me", portNode["x-custom-annotation"],
		"pre-existing x-* annotations must be carried into the merged parent schema")
}

func TestExec_DefaultRegeneratesDependencySchema(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("dep/Chart.yaml", `
apiVersion: v2
name: dep
version: 1.0.0
`)
	writeFile("dep/values.yaml", `
port: 8080
`)
	preExistingDepSchema := `{
  "$schema": "http://json-schema.org/draft-07/schema#",
  "type": "object",
  "properties": {
    "port": {
      "type": "integer",
      "x-custom-annotation": "should-be-lost"
    }
  }
}
`
	writeFile("dep/values.schema.json", preExistingDepSchema)

	writeFile("parent/Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dep
    version: 1.0.0
    repository: file://../dep
`)
	writeFile("parent/values.yaml", `
root: value
`)

	viper.Reset()
	viper.Set("chart-search-root", tmpDir)
	viper.Set("dry-run", false)
	viper.Set("no-dependencies", false)
	viper.Set("add-schema-reference", false)
	viper.Set("keep-full-comment", false)
	viper.Set("helm-docs-compatibility-mode", false)
	viper.Set("uncomment", false)
	viper.Set("output-file", "values.schema.json")
	viper.Set("dont-strip-helm-docs-prefix", false)
	viper.Set("append-newline", false)
	viper.Set("dependencies-filter", []string{})
	viper.Set("dont-add-global", true)
	viper.Set("skip-dependencies-schema-validation", false)
	viper.Set("allow-circular-dependencies", false)
	viper.Set("annotate", false)
	viper.Set("keep-existing-dep-schemas", false)
	viper.Set("value-files", []string{"values.yaml"})
	viper.Set("skip-auto-generation", []string{})
	viper.Set("log-level", "info")

	err := exec(nil, nil)
	assert.NoError(t, err)

	depSchemaPath := filepath.Join(tmpDir, "dep", "values.schema.json")
	depSchemaBytes, err := os.ReadFile(depSchemaPath)
	assert.NoError(t, err)
	assert.NotEqual(t, preExistingDepSchema, string(depSchemaBytes),
		"default mode must regenerate a dependency's values.schema.json")
}

func TestExec_NoDependenciesSkipsDependencyCharts(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("foo/Chart.yaml", `
apiVersion: v2
name: foo
version: 1.0.0
dependencies:
  - name: bar
    version: 1.0.0
    repository: file://./bar
`)
	writeFile("foo/values.yaml", `
top: 1
`)
	writeFile("foo/bar/Chart.yaml", `
apiVersion: v2
name: bar
version: 1.0.0
`)
	writeFile("foo/bar/values.yaml", `
inside: 2
`)

	viper.Reset()
	viper.Set("chart-search-root", filepath.Join(tmpDir, "foo"))
	viper.Set("dry-run", false)
	viper.Set("no-dependencies", true)
	viper.Set("add-schema-reference", false)
	viper.Set("keep-full-comment", false)
	viper.Set("helm-docs-compatibility-mode", false)
	viper.Set("uncomment", false)
	viper.Set("output-file", "values.schema.json")
	viper.Set("dont-strip-helm-docs-prefix", false)
	viper.Set("append-newline", false)
	viper.Set("dependencies-filter", []string{})
	viper.Set("dont-add-global", true)
	viper.Set("skip-dependencies-schema-validation", false)
	viper.Set("allow-circular-dependencies", false)
	viper.Set("annotate", false)
	viper.Set("keep-existing-dep-schemas", false)
	viper.Set("value-files", []string{"values.yaml"})
	viper.Set("skip-auto-generation", []string{})
	viper.Set("log-level", "info")

	err := exec(nil, nil)
	assert.NoError(t, err)

	parentSchemaPath := filepath.Join(tmpDir, "foo", "values.schema.json")
	_, err = os.Stat(parentSchemaPath)
	assert.NoError(t, err, "parent chart schema must still be generated with --no-dependencies")

	depSchemaPath := filepath.Join(tmpDir, "foo", "bar", "values.schema.json")
	_, err = os.Stat(depSchemaPath)
	assert.True(t, os.IsNotExist(err),
		"dependency chart schema must not be generated with --no-dependencies (issue #215)")
}

func TestExec_NoDependenciesSkipsInvalidDependencyValues(t *testing.T) {
	tmpDir := t.TempDir()

	writeTestFile(t, tmpDir, "parent/Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dependency
    version: 1.0.0
`)
	writeTestFile(t, tmpDir, "parent/values.yaml", "parentValue: true\n")
	writeTestFile(t, tmpDir, "parent/dependency/Chart.yaml", `
apiVersion: v2
name: dependency
version: 1.0.0
`)
	writeTestFile(t, tmpDir, "parent/dependency/values.yaml", `
# @schema
# type: string
broken: value
`)

	setStandardViper(tmpDir)
	viper.Set("no-dependencies", true)

	err := exec(nil, nil)
	assert.NoError(t, err)

	_, err = os.Stat(filepath.Join(tmpDir, "parent", "values.schema.json"))
	assert.NoError(t, err, "parent schema must be generated")
	_, err = os.Stat(filepath.Join(tmpDir, "parent", "dependency", "values.schema.json"))
	assert.True(t, os.IsNotExist(err), "invalid dependency values must not be processed")
}

func TestExec_NoDependenciesSkipsDependencyMutations(t *testing.T) {
	tests := []struct {
		name     string
		annotate bool
		addRef   bool
	}{
		{name: "annotate", annotate: true},
		{name: "add schema reference", addRef: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			dependencyValues := "dependencyValue: true\n"

			writeTestFile(t, tmpDir, "parent/Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dependency
    version: 1.0.0
`)
			writeTestFile(t, tmpDir, "parent/values.yaml", "parentValue: true\n")
			writeTestFile(t, tmpDir, "parent/dependency/Chart.yaml", `
apiVersion: v2
name: dependency
version: 1.0.0
`)
			writeTestFile(t, tmpDir, "parent/dependency/values.yaml", dependencyValues)

			setStandardViper(tmpDir)
			viper.Set("no-dependencies", true)
			viper.Set("annotate", test.annotate)
			viper.Set("add-schema-reference", test.addRef)

			assert.NoError(t, exec(nil, nil))
			actualDependencyValues, err := os.ReadFile(filepath.Join(tmpDir, "parent", "dependency", "values.yaml"))
			assert.NoError(t, err)
			assert.Equal(t, dependencyValues, string(actualDependencyValues))
		})
	}
}

func TestExec_KeepExistingSchemaFromArchivedDependencySkipsInvalidValues(t *testing.T) {
	tmpDir := t.TempDir()

	writeTestFile(t, tmpDir, "Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dependency
    version: 1.0.0
`)
	writeTestFile(t, tmpDir, "values.yaml", "parentValue: true\n")
	writeTestChartArchive(t, filepath.Join(tmpDir, "charts", "dependency-1.0.0.tgz"), []testArchiveFile{
		{
			name: "dependency/Chart.yaml",
			content: `
apiVersion: v2
name: dependency
version: 1.0.0
`,
		},
		{
			name: "dependency/values.yaml",
			content: `
# @schema
# type: integer
port: 8080
`,
		},
		{
			name: "dependency/values.schema.json",
			content: `{
  "$schema": "http://json-schema.org/draft-07/schema#",
  "type": "object",
  "properties": {
    "port": {
      "type": "integer",
      "minimum": 1
    }
  }
}`,
		},
	})

	setStandardViper(tmpDir)
	viper.Set("keep-existing-dep-schemas", true)

	assert.NoError(t, exec(nil, nil))

	parentSchemaData, err := os.ReadFile(filepath.Join(tmpDir, "values.schema.json"))
	assert.NoError(t, err)
	var parentSchema schemaDoc
	assert.NoError(t, json.Unmarshal(parentSchemaData, &parentSchema))
	dependencyProperty, ok := parentSchema.Properties["dependency"]
	assert.True(t, ok, "archived dependency schema must be merged into the parent")
	_, ok = dependencyProperty.Properties["port"]
	assert.True(t, ok, "pre-existing dependency schema must be used without parsing invalid values")
}

func TestExec_KeepExistingInvalidSchemaFallsBackToValues(t *testing.T) {
	tmpDir := t.TempDir()

	writeTestFile(t, tmpDir, "parent/Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dependency
    version: 1.0.0
`)
	writeTestFile(t, tmpDir, "parent/values.yaml", "parentValue: true\n")
	writeTestFile(t, tmpDir, "parent/dependency/Chart.yaml", `
apiVersion: v2
name: dependency
version: 1.0.0
`)
	writeTestFile(t, tmpDir, "parent/dependency/values.yaml", "generatedValue: true\n")
	writeTestFile(t, tmpDir, "parent/dependency/values.schema.json", "{invalid json")

	setStandardViper(tmpDir)
	viper.Set("keep-existing-dep-schemas", true)

	assert.NoError(t, exec(nil, nil))

	dependencySchemaData, err := os.ReadFile(filepath.Join(tmpDir, "parent", "dependency", "values.schema.json"))
	assert.NoError(t, err)
	var dependencySchema schemaDoc
	assert.NoError(t, json.Unmarshal(dependencySchemaData, &dependencySchema))
	_, ok := dependencySchema.Properties["generatedValue"]
	assert.True(t, ok, "invalid existing schema must fall back to values generation")
}

// setStandardViper applies the default viper config block used by exec().
func setStandardViper(tmpDir string) {
	viper.Reset()
	viper.Set("chart-search-root", tmpDir)
	viper.Set("dry-run", false)
	viper.Set("no-dependencies", false)
	viper.Set("add-schema-reference", false)
	viper.Set("keep-full-comment", false)
	viper.Set("helm-docs-compatibility-mode", false)
	viper.Set("uncomment", false)
	viper.Set("output-file", "values.schema.json")
	viper.Set("dont-strip-helm-docs-prefix", false)
	viper.Set("append-newline", false)
	viper.Set("dependencies-filter", []string{})
	viper.Set("dont-add-global", false)
	viper.Set("skip-dependencies-schema-validation", false)
	viper.Set("allow-circular-dependencies", false)
	viper.Set("annotate", false)
	viper.Set("keep-existing-dep-schemas", false)
	viper.Set("value-files", []string{"values.yaml"})
	viper.Set("skip-auto-generation", []string{})
	viper.Set("log-level", "info")
}

// Fix 1: a failed schema write must surface an error and exit non-zero,
// not silently exit 0.
func TestExec_WriteFailureReturnsError(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("chart/Chart.yaml", `
apiVersion: v2
name: chart
version: 1.0.0
`)
	writeFile("chart/values.yaml", `
key: value
`)

	// Pre-create a directory where the output file should go, so os.WriteFile fails.
	err := os.MkdirAll(filepath.Join(tmpDir, "chart", "values.schema.json"), 0o755)
	assert.NoError(t, err)

	setStandardViper(tmpDir)

	err = exec(nil, nil)
	assert.Error(t, err, "a failed schema write must return a non-nil error")
}

// Fix 2: nesting a dependency into a parent with nil Properties must not panic.
// Parent has an empty values.yaml and --dont-add-global is set, so Properties stays nil.
func TestExec_NilParentPropertiesWithDependency(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(relPath, content string) {
		path := filepath.Join(tmpDir, relPath)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		assert.NoError(t, err)
		err = os.WriteFile(path, []byte(content), 0o644)
		assert.NoError(t, err)
	}

	writeFile("dep/Chart.yaml", `
apiVersion: v2
name: dep
version: 1.0.0
`)
	writeFile("dep/values.yaml", `
key: value
`)

	writeFile("parent/Chart.yaml", `
apiVersion: v2
name: parent
version: 1.0.0
dependencies:
  - name: dep
    version: 1.0.0
`)
	// Empty values.yaml -> nil Properties when dont-add-global is set.
	writeFile("parent/values.yaml", "")

	setStandardViper(tmpDir)
	viper.Set("dont-add-global", true)

	err := exec(nil, nil)
	assert.NoError(t, err)

	parentSchemaPath := filepath.Join(tmpDir, "parent", "values.schema.json")
	parentSchemaBytes, err := os.ReadFile(parentSchemaPath)
	assert.NoError(t, err)

	var parentSchema schemaDoc
	err = json.Unmarshal(parentSchemaBytes, &parentSchema)
	assert.NoError(t, err)

	_, ok := parentSchema.Properties["dep"]
	assert.True(t, ok, "dependency must be nested under parent properties")
}

func TestParseConditionPaths(t *testing.T) {
	tests := []struct {
		name      string
		condition string
		expected  [][]string
	}{
		{
			name:      "single dotted path",
			condition: "foo.enabled",
			expected:  [][]string{{"foo", "enabled"}},
		},
		{
			name:      "comma-separated fallbacks",
			condition: "foo.enabled,bar.enabled",
			expected:  [][]string{{"foo", "enabled"}, {"bar", "enabled"}},
		},
		{
			name:      "whitespace around comma parts",
			condition: "foo.enabled , bar.enabled",
			expected:  [][]string{{"foo", "enabled"}, {"bar", "enabled"}},
		},
		{
			name:      "alias retained for parent context resolution",
			condition: "myalias.enabled",
			expected:  [][]string{{"myalias", "enabled"}},
		},
		{
			name:      "single-segment path is skipped",
			condition: "enabled",
			expected:  nil,
		},
		{
			name:      "deeply nested path",
			condition: "foo.sub.enabled",
			expected:  [][]string{{"foo", "sub", "enabled"}},
		},
		{
			name:      "empty condition",
			condition: "",
			expected:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseConditionPaths(tt.condition)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestCompileFinalSchema(t *testing.T) {
	// Valid schema with an external $ref compiles cleanly thanks to the stub loader.
	valid := []byte(`{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"properties": {
			"ext": {"$ref": "https://example.com/schemas/thing.json"}
		}
	}`)
	_, err := compileFinalSchema(valid)
	assert.NoError(t, err, "valid schema with external ref must compile")

	// Dangling internal $ref must fail compilation.
	dangling := []byte(`{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"properties": {
			"broken": {"$ref": "#/definitions/doesNotExist"}
		}
	}`)
	_, err = compileFinalSchema(dangling)
	assert.Error(t, err, "dangling internal $ref must fail compilation")
}

func TestCompileFinalSchema_RefFragments(t *testing.T) {
	// The stub holds every pointer looked up in an external document: two in one
	// document, one below another, escaped ones and an empty one. The internal
	// ref to "#/not" must not end up in it.
	compiled, err := compileFinalSchema([]byte(`{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"not": {"required": ["forbidden"]},
		"properties": {
			"a": {"$ref": "https://example.com/thing.json#/definitions/duration"},
			"b": {"$ref": "https://example.com/thing.json#/definitions/duration/properties/unit"},
			"c": {"$ref": "other.json#/$defs/a~1b~0c%20d"},
			"d": {"$ref": "https://example.com/thing.json#"},
			"e": {"$ref": "https://example.com/plain.json"},
			"f": {"anyOf": [{"$ref": "https://example.com/thing.json#/definitions/inAnyOf"}]},
			"g": {"$ref": "#/not"}
		}
	}`))
	require.NoError(t, err)
	assert.NoError(t, compiled.Validate(map[string]any{"a": "30s", "b": "s", "c": 1, "d": 2, "e": 3, "f": 4}))

	// A pointer into an array is still not found, and does not break the stub.
	_, err = compileFinalSchema([]byte(`{"properties": {"a": {"$ref": "https://example.com/thing.json#/oneOf/0"}}}`))
	var notFound *jsonschema.JSONPointerNotFoundError
	assert.ErrorAs(t, err, &notFound)
}

func TestExec_DependencyBooleanConditionMatchesKey(t *testing.T) {
	for _, test := range []struct {
		name, alias, condition string
		boolean                bool
	}{
		{name: "unrelated dotless", condition: "otherEnabled"},
		{name: "own name", condition: "child", boolean: true},
		{name: "comma separated", condition: "other.enabled, child", boolean: true},
		{name: "alias", alias: "backend", condition: " otherEnabled, backend ", boolean: true},
		{name: "raw name with alias", alias: "backend", condition: "child"},
		{name: "nested flag", condition: "child.enabled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			chartContent := "apiVersion: v2\nname: parent\nversion: 1.0.0\ndependencies:\n  - name: child\n    version: 1.0.0\n    condition: '" + test.condition + "'\n"
			key := "child"
			if test.alias != "" {
				chartContent += "    alias: " + test.alias + "\n"
				key = test.alias
			}
			writeTestFile(t, root, "Chart.yaml", chartContent)
			writeTestFile(t, root, "values.yaml", "{}\n")
			writeTestFile(t, root, "charts/child/Chart.yaml", "apiVersion: v2\nname: child\nversion: 1.0.0\n")
			writeTestFile(t, root, "charts/child/values.yaml", "port: 80\n")
			setStandardViper(root)
			require.NoError(t, exec(nil, nil))
			doc := readTestSchema(t, filepath.Join(root, "values.schema.json"))
			if test.boolean {
				assert.Equal(t, stringOrArray{"object", "boolean"}, doc.Properties[key].Type)
			} else {
				assert.Equal(t, stringOrArray{"object"}, doc.Properties[key].Type)
			}
		})
	}
}

func TestExec_NestedDependencyRootConstraints(t *testing.T) {
	for _, skipValidation := range []bool{false, true} {
		t.Run(fmt.Sprint(skipValidation), func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "Chart.yaml", "apiVersion: v2\nname: parent\nversion: 1.0.0\ndependencies:\n  - name: child\n    alias: backend\n    version: 1.0.0\n")
			writeTestFile(t, root, "values.yaml", "{}\n")
			writeTestFile(t, root, "charts/child/Chart.yaml", "apiVersion: v2\nname: child\nversion: 1.0.0\n")
			writeTestFile(t, root, "charts/child/values.yaml", "# @schema.root\n# additionalProperties: false\n# patternProperties:\n#   '^extra-':\n#     type: object\n#     properties:\n#       leaf: {type: string, required: true}\n# @schema.root\nport: 80\n")
			setStandardViper(root)
			viper.Set("skip-dependencies-schema-validation", skipValidation)
			require.NoError(t, exec(nil, nil))
			data, err := os.ReadFile(filepath.Join(root, "values.schema.json"))
			require.NoError(t, err)
			var doc schema.Schema
			require.NoError(t, json.Unmarshal(data, &doc))
			backend := doc.Properties["backend"]
			require.NotNil(t, backend)
			assert.Equal(t, skipValidation, backend.AdditionalProperties)
			require.Contains(t, backend.PatternProperties, "^extra-")
			assert.Empty(t, backend.PatternProperties["^extra-"].Required.Strings)
			childData, err := os.ReadFile(filepath.Join(root, "charts/child/values.schema.json"))
			require.NoError(t, err)
			var child schema.Schema
			require.NoError(t, json.Unmarshal(childData, &child))
			assert.Equal(t, false, child.AdditionalProperties)
			assert.Equal(t, []string{"leaf"}, child.PatternProperties["^extra-"].Required.Strings)
		})
	}
}

func TestExec_MissingDependencyValuesAndDeterminism(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "Chart.yaml", "apiVersion: v2\nname: parent\nversion: 1.0.0\ndependencies:\n  - name: child\n    version: 1.0.0\n")
	writeTestFile(t, root, "values.yaml", "# @schema\n# properties:\n#   zebra: {type: string, required: true}\n#   alpha: {type: string, required: true}\n# @schema\nconfig: {}\nbase: &base {value: 0x10}\nmerged: {<<: *base}\narray: [1, 2, 3]\n")
	writeTestFile(t, root, "charts/child/Chart.yaml", "apiVersion: v2\nname: child\nversion: 1.0.0\n")
	setStandardViper(root)
	var previous []byte
	for range 20 {
		require.NoError(t, exec(nil, nil))
		data, err := os.ReadFile(filepath.Join(root, "values.schema.json"))
		require.NoError(t, err)
		if previous != nil {
			require.Equal(t, previous, data)
		}
		previous = data
	}
	doc := readTestSchema(t, filepath.Join(root, "values.schema.json"))
	require.Contains(t, doc.Properties, "child")
	require.FileExists(t, filepath.Join(root, "charts/child/values.schema.json"))
	viper.Set("check", true)
	require.NoError(t, exec(nil, nil))

	for _, mode := range []string{"annotate", "add-schema-reference"} {
		setStandardViper(root)
		viper.Set(mode, true)
		require.NoError(t, os.Remove(filepath.Join(root, "charts/child/values.schema.json")))
		require.NoError(t, exec(nil, nil))
		require.NoFileExists(t, filepath.Join(root, "charts/child/values.yaml"))
		require.NoFileExists(t, filepath.Join(root, "charts/child/values.schema.json"))
		setStandardViper(root)
		require.NoError(t, exec(nil, nil))
	}
}

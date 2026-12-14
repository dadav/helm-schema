package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validateValuesChart = "apiVersion: v2\nname: demo\nversion: 1.0.0\n"

const validateValuesBase = `# @schema
# minimum: 10
# @schema
replicas: 10
image:
  # @schema
  # $ref: tag.schema.json
  # @schema
  tag: stable
`

func writeValidateValuesChart(t *testing.T, override string) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, root, "Chart.yaml", validateValuesChart)
	writeTestFile(t, root, "values.yaml", validateValuesBase)
	writeTestFile(t, root, "tag.schema.json", `{"type": "string", "enum": ["stable", "edge"]}`)
	writeTestFile(t, root, "prod.yaml", override)
	return root
}

func readChartFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(root, entry.Name()))
		require.NoError(t, err)
		files[entry.Name()] = string(content)
	}
	return files
}

func errorLogs(hook *logtest.Hook) string {
	var messages []string
	for _, entry := range hook.AllEntries() {
		if entry.Level <= log.ErrorLevel {
			messages = append(messages, entry.Message)
		}
	}
	return strings.Join(messages, "\n")
}

func TestExecValidateValuesAcceptsValidMergedValues(t *testing.T) {
	root := writeValidateValuesChart(t, "replicas: 12\nimage:\n  tag: edge\n")
	setStandardViper(root)
	viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
	viper.Set("validate-values", true)

	require.NoError(t, exec(nil, nil))
	assert.FileExists(t, filepath.Join(root, "values.schema.json"))
}

func TestExecValidateValuesRejectsInvalidMergedValues(t *testing.T) {
	root := writeValidateValuesChart(t, "replicas: 1\nimage:\n  tag: latest\n")
	before := readChartFiles(t, root)
	hook := logtest.NewGlobal()
	defer hook.Reset()

	setStandardViper(root)
	viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
	viper.Set("validate-values", true)

	err := exec(nil, nil)
	require.ErrorContains(t, err, "values do not satisfy the generated schema")
	assert.Equal(t, before, readChartFiles(t, root), "no files may be written when values are invalid")

	logs := errorLogs(hook)
	assert.Contains(t, logs, "Values of chart demo")
	assert.Contains(t, logs, filepath.Join(root, "prod.yaml"))
	assert.Contains(t, logs, "/replicas: minimum: got 1, want 10")
	assert.Contains(t, logs, "/image/tag: value must be one of")
}

func TestExecValidateValuesUsesMergedValuesOnly(t *testing.T) {
	root := writeValidateValuesChart(t, "replicas: 1\n")
	setStandardViper(root)
	viper.Set("validate-values", true)

	require.NoError(t, exec(nil, nil), "prod.yaml is not configured and must not be validated")

	setStandardViper(root)
	viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
	require.NoError(t, exec(nil, nil), "validation must stay disabled without the flag")
}

func TestExecValidateValuesWithCheckAndDryRunDoesNotModifyFiles(t *testing.T) {
	for _, test := range []struct {
		name     string
		override string
		mode     string
		errText  string
	}{
		{name: "check valid", override: "replicas: 11\n", mode: "check"},
		{name: "check invalid", override: "replicas: 1\n", mode: "check", errText: "values do not satisfy"},
		{name: "dry-run valid", override: "replicas: 11\n", mode: "dry-run"},
		{name: "dry-run invalid", override: "replicas: 1\n", mode: "dry-run", errText: "values do not satisfy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := writeValidateValuesChart(t, test.override)
			setStandardViper(root)
			viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
			require.NoError(t, exec(nil, nil))
			before := readChartFiles(t, root)

			setStandardViper(root)
			viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
			viper.Set("validate-values", true)
			viper.Set(test.mode, true)

			err := exec(nil, nil)
			if test.errText != "" {
				require.ErrorContains(t, err, test.errText)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, before, readChartFiles(t, root))
		})
	}
}

func TestExecValidateValuesRejectsAnnotate(t *testing.T) {
	root := writeValidateValuesChart(t, "replicas: 11\n")
	before := readChartFiles(t, root)
	setStandardViper(root)
	viper.Set("validate-values", true)
	viper.Set("annotate", true)

	require.ErrorContains(t, exec(nil, nil), "--validate-values cannot be combined with --annotate")
	assert.Equal(t, before, readChartFiles(t, root))
}

func TestExecFailsForMissingLocalSchemaReference(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "Chart.yaml", validateValuesChart)
	writeTestFile(t, root, "values.yaml", "# @schema\n# $ref: missing-file.json\n# @schema\nport: 80\n")
	hook := logtest.NewGlobal()
	defer hook.Reset()
	setStandardViper(root)

	require.Error(t, exec(nil, nil))
	assert.NoFileExists(t, filepath.Join(root, "values.schema.json"))
	assert.Contains(t, errorLogs(hook), `failed to resolve local $ref "missing-file.json"`)
}

func TestExecRejectsInvalidValuesDocuments(t *testing.T) {
	for _, content := range []string{"a: 1\na: 2\n", "a: 1\n---\nb: 2\n", "- a\n", "a: &x\n  b: *x\n"} {
		root := t.TempDir()
		writeTestFile(t, root, "Chart.yaml", validateValuesChart)
		writeTestFile(t, root, "values.yaml", content)
		setStandardViper(root)

		require.Error(t, exec(nil, nil), "content %q", content)
		assert.NoFileExists(t, filepath.Join(root, "values.schema.json"))
	}
}

func TestExecValidateValuesDefersSchemaReferenceUntilValidationSucceeds(t *testing.T) {
	invalidRoot := writeValidateValuesChart(t, "replicas: 1\n")
	before := readChartFiles(t, invalidRoot)
	setStandardViper(invalidRoot)
	viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
	viper.Set("validate-values", true)
	viper.Set("add-schema-reference", true)

	require.ErrorContains(t, exec(nil, nil), "values do not satisfy the generated schema")
	assert.Equal(t, before, readChartFiles(t, invalidRoot), "the schema reference must not be written when validation fails")

	validatedRoot := writeValidateValuesChart(t, "replicas: 11\n")
	setStandardViper(validatedRoot)
	viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
	viper.Set("validate-values", true)
	viper.Set("add-schema-reference", true)
	require.NoError(t, exec(nil, nil))

	plainRoot := writeValidateValuesChart(t, "replicas: 11\n")
	setStandardViper(plainRoot)
	viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
	viper.Set("add-schema-reference", true)
	require.NoError(t, exec(nil, nil))

	validated := readChartFiles(t, validatedRoot)
	plain := readChartFiles(t, plainRoot)
	assert.True(t, strings.HasPrefix(validated["values.yaml"], "# yaml-language-server: $schema=values.schema.json\n"))
	assert.Equal(t, plain["values.yaml"], validated["values.yaml"])
	assert.Equal(t, plain["values.schema.json"], validated["values.schema.json"], "deferring the reference must not change the generated schema")

	setStandardViper(validatedRoot)
	viper.Set("value-files", []string{"values.yaml", "prod.yaml"})
	viper.Set("validate-values", true)
	viper.Set("add-schema-reference", true)
	require.NoError(t, exec(nil, nil))
	assert.Equal(t, validated, readChartFiles(t, validatedRoot), "an existing reference must not be added twice")
}

func TestExecValidateValuesWithSchemaReferenceAndDryRunDoesNotModifyFiles(t *testing.T) {
	root := writeValidateValuesChart(t, "replicas: 11\n")
	before := readChartFiles(t, root)
	setStandardViper(root)
	viper.Set("validate-values", true)
	viper.Set("add-schema-reference", true)
	viper.Set("dry-run", true)

	require.NoError(t, exec(nil, nil))
	assert.Equal(t, before, readChartFiles(t, root))
}

func TestExecFailsForMissingNestedLocalSchemaReference(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "Chart.yaml", validateValuesChart)
	writeTestFile(t, root, "values.yaml", "# @schema\n# items:\n#   $ref: missing.json\n# @schema\nlist: []\n")
	hook := logtest.NewGlobal()
	defer hook.Reset()
	setStandardViper(root)

	require.Error(t, exec(nil, nil))
	assert.NoFileExists(t, filepath.Join(root, "values.schema.json"))
	assert.Contains(t, errorLogs(hook), `failed to resolve $ref in items: failed to resolve local $ref "missing.json"`)
}

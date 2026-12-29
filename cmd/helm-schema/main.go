package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/dadav/helm-schema/pkg/chart"
	"github.com/dadav/helm-schema/pkg/chart/searching"
	"github.com/dadav/helm-schema/pkg/schema"
	"github.com/dadav/helm-schema/pkg/util"
	"github.com/santhosh-tekuri/jsonschema/v6"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// getDependencyNames extracts dependency names (or aliases if present) from a chart
// filtering based on the provided dependenciesFilterMap
func getDependencyNames(dependencies []*chart.Dependency, dependenciesFilterMap map[string]bool) []string {
	var depNames []string
	for _, dep := range dependencies {
		if dep == nil || (len(dependenciesFilterMap) > 0 && !dependenciesFilterMap[dep.Name]) {
			continue
		}
		if dep.Alias != "" {
			depNames = append(depNames, dep.Alias)
		} else if dep.Name != "" {
			depNames = append(depNames, dep.Name)
		}
	}
	return depNames
}

// mergeSchemaProperties merges properties from source to target schema.
// It skips "global" and properties in the skip map, and returns merged property names.
// Follows Helm's value coalescing behavior with one exception:
// - If target has explicit @schema annotation (HasData=true), target wins
// - If target only has inferred schema (HasData=false), source wins
func mergeSchemaProperties(
	target *schema.Schema,
	source *schema.Schema,
	skip map[string]bool,
	sourceName string,
	targetName string,
) map[string]bool {
	merged := make(map[string]bool)

	if source.Properties == nil {
		return merged
	}

	if target.Properties == nil {
		target.Properties = make(map[string]*schema.Schema)
	}

	for propName, propSchema := range source.Properties {
		if propName == "global" {
			continue
		}
		if skip != nil && skip[propName] {
			continue
		}
		existingProp, exists := target.Properties[propName]
		if !exists {
			target.Properties[propName] = propSchema
			merged[propName] = true
		} else if !existingProp.HasData && propSchema.HasData {
			// Target only has inferred schema, source has explicit annotation - source wins
			target.Properties[propName] = propSchema
			merged[propName] = true
			log.Debugf("Property %s from %s replaces inferred schema in %s", propName, sourceName, targetName)
		} else if existingProp.HasData {
			// Target has explicit @schema annotation, keep it
			log.Debugf("Property %s from %s skipped: %s has explicit @schema annotation", propName, sourceName, targetName)
		} else {
			// Both are inferred schemas, keep target (first wins)
			log.Debugf("Property %s from %s skipped: both schemas are inferred, keeping first", propName, sourceName)
		}
	}

	return merged
}

// processImportValues processes the import-values directive for a dependency.
// It returns a map of property names that were imported (to track what was handled).
func processImportValues(
	parentSchema *schema.Schema,
	depSchema *schema.Schema,
	dep *chart.Dependency,
	parentChartName string,
) map[string]bool {
	importedProps := make(map[string]bool)

	if len(dep.ImportValues) == 0 {
		return importedProps
	}

	for _, importValue := range dep.ImportValues {
		var childPath, parentPath string

		switch v := importValue.(type) {
		case string:
			// Simple form: "defaults" -> imports from exports.<value> to root
			childPath = "exports." + v
			parentPath = ""
		case map[string]interface{}:
			// Complex form: {child: "path", parent: "path"}
			if child, ok := v["child"].(string); ok {
				childPath = child
			}
			if parent, ok := v["parent"].(string); ok {
				parentPath = parent
			}
		case map[interface{}]interface{}:
			// YAML sometimes produces this type variation
			if child, ok := v["child"].(string); ok {
				childPath = child
			}
			if parent, ok := v["parent"].(string); ok {
				parentPath = parent
			}
		default:
			log.Warnf("Unknown import-values format for dependency %s in chart %s: %T", dep.Name, parentChartName, importValue)
			continue
		}

		if childPath == "" {
			log.Warnf("Empty child path in import-values for dependency %s in chart %s", dep.Name, parentChartName)
			continue
		}

		// Get the source schema from the dependency
		sourceSchema := depSchema.GetPropertyAtPath(childPath)
		if sourceSchema == nil {
			log.Warnf("Could not find path %q in dependency %s schema for chart %s", childPath, dep.Name, parentChartName)
			continue
		}

		if sourceSchema.Properties == nil {
			log.Warnf("No properties found at path %q in dependency %s for chart %s", childPath, dep.Name, parentChartName)
			continue
		}

		// Determine target schema in parent
		var targetSchema *schema.Schema
		if parentPath == "" {
			targetSchema = parentSchema
		} else {
			targetSchema = parentSchema.SetPropertyAtPath(parentPath)
		}

		merged := mergeSchemaProperties(
			targetSchema,
			sourceSchema,
			nil,
			fmt.Sprintf("import-values of %s", dep.Name),
			parentChartName,
		)
		targetPathDisplay := parentPath
		if targetPathDisplay == "" {
			targetPathDisplay = "root"
		}
		for k := range merged {
			importedProps[k] = true
			log.Debugf("Imported property %q from %s.%s to %s in chart %s",
				k, dep.Name, childPath, targetPathDisplay, parentChartName)
		}
	}

	return importedProps
}

// parseConditionPaths parses a Helm dependency condition string into one or more
// property paths that should receive a boolean marker in the target schema.
//
// Helm conditions may contain comma-separated fallback paths (e.g.
// "a.enabled,b.enabled"); Helm honors the first path that exists, but for schema
// generation every fallback path is a valid location for the boolean, so all of
// them are returned. Single-segment paths (e.g. "enabled") are skipped because
// they cannot be nested under a dependency property.
func parseConditionPaths(condition string) [][]string {
	var paths [][]string
	for _, part := range strings.Split(condition, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		conditionKeys := strings.Split(part, ".")
		if len(conditionKeys) == 1 {
			continue
		}
		if conditionKeys[0] == "" {
			continue
		}
		paths = append(paths, conditionKeys)
	}
	return paths
}

func conditionTargets(graph *chart.Graph, parentID string, depIndex int, prefix string) []string {
	dependencies := graph.Charts[parentID].Chart.Dependencies
	bindings := graph.Dependencies[parentID]
	var targets []string
	for index, sibling := range dependencies {
		if sibling == nil || bindings[index] == "" {
			continue
		}
		name := sibling.Name
		if sibling.Alias != "" {
			name = sibling.Alias
		}
		if name == prefix && !slices.Contains(targets, bindings[index]) {
			targets = append(targets, bindings[index])
		}
	}
	// Parent property names, including aliases, take precedence over the raw
	// chart name. Retain raw-name conditions when no parent property matches.
	if len(targets) == 0 && prefix == dependencies[depIndex].Name && bindings[depIndex] != "" {
		targets = append(targets, bindings[depIndex])
	}
	return targets
}

// stubURLLoader resolves any external ($ref) URL to a permissive schema so that
// final-schema compilation stays hermetic: no network access and no dependency
// on external schema files existing. It still lets the compiler catch
// structurally invalid output and broken internal refs.
type stubURLLoader map[string]any

func (l stubURLLoader) Load(_ string) (any, error) {
	// The stub only holds empty schemas, which match everything.
	return map[string]any(l), nil
}

var (
	// arrayPointer matches a JSON pointer that indexes into an array keyword.
	arrayPointer     = regexp.MustCompile(`/(allOf|anyOf|oneOf|prefixItems)/\d`)
	pointerUnescaper = strings.NewReplacer("~1", "/", "~0", "~")
)

// addPointers adds an empty schema to the stub at every JSON pointer that a $ref
// with a URL names, so that the pointer resolves. Pointers into arrays are left
// out, as the stub only holds objects.
func (l stubURLLoader) addPointers(node any) {
	switch node := node.(type) {
	case map[string]any:
		ref, _ := node["$ref"].(string)
		address, fragment, _ := strings.Cut(ref, "#")
		pointer, _ := url.PathUnescape(fragment)
		if address != "" && strings.HasPrefix(pointer, "/") && !arrayPointer.MatchString(pointer) {
			target := map[string]any(l)
			for _, token := range strings.Split(pointer[1:], "/") {
				token = pointerUnescaper.Replace(token)
				if target[token] == nil {
					target[token] = map[string]any{}
				}
				target = target[token].(map[string]any)
			}
		}
		for _, child := range node {
			l.addPointers(child)
		}
	case []any:
		for _, child := range node {
			l.addPointers(child)
		}
	}
}

// compileFinalSchema compiles the serialized final schema against Draft 7 to
// verify it is structurally valid and that all internal $refs resolve. External
// refs are stubbed via stubURLLoader.
func compileFinalSchema(jsonStr []byte) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(jsonStr))
	if err != nil {
		return nil, fmt.Errorf("failed to parse generated schema: %w", err)
	}
	stub := stubURLLoader{}
	stub.addPointers(doc)
	c := jsonschema.NewCompiler()
	c.UseLoader(stub)
	if err := c.AddResource("values.schema.json", doc); err != nil {
		return nil, fmt.Errorf("failed to add generated schema: %w", err)
	}
	compiled, err := c.Compile("values.schema.json")
	if err != nil {
		return nil, fmt.Errorf("generated schema is not valid: %w", err)
	}
	return compiled, nil
}

// valuesViolations validates merged values against a compiled schema and
// returns one "<instance path>: <violated rule>" line per reported violation.
func valuesViolations(compiled *jsonschema.Schema, values any) ([]string, error) {
	err := compiled.Validate(values)
	if err == nil {
		return nil, nil
	}
	var validationErr *jsonschema.ValidationError
	if !errors.As(err, &validationErr) {
		return nil, fmt.Errorf("failed to validate values: %w", err)
	}
	var violations []string
	for _, unit := range validationErr.BasicOutput().Errors {
		if unit.Error == nil {
			continue
		}
		path := unit.InstanceLocation
		if path == "" {
			path = "/"
		}
		violations = append(violations, fmt.Sprintf("%s: %s (schema %s)", path, unit.Error.String(), unit.KeywordLocation))
	}
	if len(violations) == 0 {
		violations = append(violations, validationErr.Error())
	}
	return violations, nil
}

type finalSchemaOutput struct {
	result   *schema.Result
	resultID string
	jsonStr  []byte
}

func exec(cmd *cobra.Command, _ []string) error {
	configureLogging()

	var skipAutoGeneration, valueFileNames []string

	chartSearchRoot := viper.GetString("chart-search-root")
	dryRun := viper.GetBool("dry-run")
	noDeps := viper.GetBool("no-dependencies")
	addSchemaReference := viper.GetBool("add-schema-reference")
	keepFullComment := viper.GetBool("keep-full-comment")
	helmDocsCompatibilityMode := viper.GetBool("helm-docs-compatibility-mode")
	uncomment := viper.GetBool("uncomment")
	outFile := viper.GetString("output-file")
	dontRemoveHelmDocsPrefix := viper.GetBool("dont-strip-helm-docs-prefix")
	appendNewline := viper.GetBool("append-newline")
	dependenciesFilter := viper.GetStringSlice("dependencies-filter")
	dependenciesFilterMap := make(map[string]bool)
	dontAddGlobal := viper.GetBool("dont-add-global")
	skipDepsSchemaValidation := viper.GetBool("skip-dependencies-schema-validation")
	allowCircularDeps := viper.GetBool("allow-circular-dependencies")
	annotate := viper.GetBool("annotate")
	keepExistingDepSchemas := viper.GetBool("keep-existing-dep-schemas")
	check := viper.GetBool("check")
	validateValues := viper.GetBool("validate-values")
	if validateValues && annotate {
		return errors.New("--validate-values cannot be combined with --annotate")
	}
	if check {
		if dryRun {
			return errors.New("--check cannot be combined with --dry-run")
		}
		if annotate {
			return errors.New("--check cannot be combined with --annotate")
		}
		if addSchemaReference {
			return errors.New("--check cannot be combined with --add-schema-reference")
		}
	}
	for _, dep := range dependenciesFilter {
		dependenciesFilterMap[dep] = true
	}
	if err := viper.UnmarshalKey("value-files", &valueFileNames); err != nil {
		return err
	}
	if err := viper.UnmarshalKey("skip-auto-generation", &skipAutoGeneration); err != nil {
		return err
	}
	workersCount := runtime.NumCPU() * 2

	skipConfig, err := schema.NewSkipAutoGenerationConfig(skipAutoGeneration)
	if err != nil {
		return err
	}

	resultsChan := make(chan schema.Result)
	results := []*schema.Result{}
	tempDir, archives, archiveErrors := searching.DiscoverArchivesWithSources(chartSearchRoot)
	if tempDir != "" {
		defer os.RemoveAll(tempDir)
	}
	for _, archiveErr := range archiveErrors {
		log.Error(archiveErr)
	}
	if len(archiveErrors) > 0 {
		return errors.New("archive discovery failed")
	}

	discoveredCharts, discoveryErrors := searching.DiscoverChartsWithSources(
		chartSearchRoot,
		chartSearchRoot,
		"Chart.yaml",
		dependenciesFilterMap,
		archives,
	)
	for _, discoveryErr := range discoveryErrors {
		log.Error(discoveryErr)
	}
	if len(discoveryErrors) > 0 {
		return errors.New("chart discovery failed")
	}

	graph, err := chart.ResolveGraph(discoveredCharts, dependenciesFilterMap)
	if err != nil {
		return err
	}

	workerChartPaths := make([]string, 0, len(discoveredCharts))
	for _, discovered := range discoveredCharts {
		if noDeps && graph.IsDependency[discovered.ID] {
			log.Debugf("Skipping dependency chart %s (--no-dependencies)", discovered.Chart.Name)
			continue
		}

		if !annotate && keepExistingDepSchemas && graph.IsDependency[discovered.ID] {
			schemaPath := filepath.Join(filepath.Dir(discovered.Path), outFile)
			schemaData, readErr := os.ReadFile(schemaPath)
			if readErr == nil {
				var existingSchema schema.Schema
				if unmarshalErr := json.Unmarshal(schemaData, &existingSchema); unmarshalErr == nil {
					chartFile := discovered.Chart
					results = append(results, &schema.Result{
						ChartPath:         discovered.Path,
						Chart:             &chartFile,
						Schema:            existingSchema,
						PreExistingSchema: true,
					})
					log.Debugf("Using pre-existing schema for dependency chart %s", discovered.Chart.Name)
					continue
				} else {
					log.Warnf("Found existing %s for dependency %s but failed to parse it: %s; regenerating from values", outFile, discovered.Chart.Name, unmarshalErr)
				}
			} else if !os.IsNotExist(readErr) {
				log.Warnf("Failed to read existing %s for dependency %s: %s; regenerating from values", outFile, discovered.Chart.Name, readErr)
			} else {
				log.Debugf("No existing %s found for dependency %s; regenerating from values", outFile, discovered.Chart.Name)
			}
		}

		workerChartPaths = append(workerChartPaths, discovered.Path)
	}

	queue := make(chan string, len(workerChartPaths))
	for _, chartPath := range workerChartPaths {
		queue <- chartPath
	}
	close(queue)

	wg := sync.WaitGroup{}

	for i := 0; i < workersCount; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()
			schema.Worker(schema.WorkerOptions{
				DryRun:                    dryRun,
				Uncomment:                 uncomment,
				AddSchemaReference:        addSchemaReference,
				KeepFullComment:           keepFullComment,
				HelmDocsCompatibilityMode: helmDocsCompatibilityMode,
				DontRemoveHelmDocsPrefix:  dontRemoveHelmDocsPrefix,
				DontAddGlobal:             dontAddGlobal,
				Annotate:                  annotate,
				ValidateValues:            validateValues,
				ValueFileNames:            valueFileNames,
				SkipAutoGenerationConfig:  skipConfig,
				OutFile:                   outFile,
			}, queue, resultsChan)
		}()
	}

	// Close resultsChan after all workers are done
	go func() {
		wg.Wait()
		close(resultsChan)
	}()

	for res := range resultsChan {
		results = append(results, &res)
	}
	slices.SortFunc(results, func(a, b *schema.Result) int {
		return strings.Compare(graph.IDByPath[a.ChartPath], graph.IDByPath[b.ChartPath])
	})

	// Report every worker failure before sorting, including results whose chart
	// metadata could not be read. A cycle must not hide an input error.
	foundErrors := false
	for _, result := range results {
		if len(result.Errors) == 0 {
			continue
		}
		foundErrors = true
		entry := log.WithFields(log.Fields{
			"chart_source": graph.IDByPath[result.ChartPath],
			"chart_path":   result.ChartPath,
			"error_count":  len(result.Errors),
		})
		for _, err := range result.Errors {
			entry.Error(err)
		}
	}
	if foundErrors {
		return errors.New("some errors were found")
	}
	if annotate {
		return nil
	}

	if !noDeps {
		results, err = schema.TopoSort(results, graph, allowCircularDeps)
		if err != nil {
			return err
		}
	}

	conditionsToPatch := make(map[string][][]string)
	if !noDeps {
		for _, result := range results {
			if result.Chart == nil {
				continue
			}
			parentID := graph.IDByPath[result.ChartPath]
			for index, dep := range result.Chart.Dependencies {
				if dep == nil || (len(dependenciesFilterMap) > 0 && !dependenciesFilterMap[dep.Name]) {
					continue
				}

				if dep.Condition != "" {
					for _, path := range parseConditionPaths(dep.Condition) {
						for _, target := range conditionTargets(graph, parentID, index, path[0]) {
							conditionsToPatch[target] = append(conditionsToPatch[target], path[1:])
						}
					}
				}
			}
		}
	}

	chartIDToResult := make(map[string]*schema.Result)
	staleFound := false
	valuesInvalid := false
	var outputs []finalSchemaOutput

	for _, result := range results {
		resultID := graph.IDByPath[result.ChartPath]
		if result.Chart == nil {
			log.Warnf("Skipping result with nil Chart at path: %s", result.ChartPath)
			continue
		}

		log.Debugf("Processing result for chart: %s (%s)", result.Chart.Name, result.ChartPath)
		if !noDeps {
			if patches, ok := conditionsToPatch[resultID]; ok {
				for _, patch := range patches {
					schemaToPatch := &result.Schema
					lastIndex := len(patch) - 1
					for i, key := range patch {
						// Ensure Properties map is initialized
						if schemaToPatch.Properties == nil {
							schemaToPatch.Properties = make(map[string]*schema.Schema)
						}
						if alreadyPresentSchema, ok := schemaToPatch.Properties[key]; !ok {
							log.Debugf(
								"Patching conditional field \"%s\" into schema of chart %s",
								key,
								result.Chart.Name,
							)
							if i == lastIndex {
								schemaToPatch.Properties[key] = &schema.Schema{
									Type:        []string{"boolean"},
									Title:       key,
									Description: "Conditional property used in parent chart",
								}
							} else {
								schemaToPatch.Properties[key] = &schema.Schema{
									Type:       []string{"object"},
									Title:      key,
									Properties: make(map[string]*schema.Schema),
								}
								schemaToPatch = schemaToPatch.Properties[key]
							}
						} else {
							schemaToPatch = alreadyPresentSchema
						}
					}
				}
			}

			for index, dep := range result.Chart.Dependencies {
				if dep == nil || (len(dependenciesFilterMap) > 0 && !dependenciesFilterMap[dep.Name]) {
					continue
				}

				if dep.Name != "" {
					if dependencyResult, ok := chartIDToResult[graph.Dependencies[resultID][index]]; ok {
						log.Debugf(
							"Found chart of dependency %s (%s)",
							dependencyResult.Chart.Name,
							dependencyResult.ChartPath,
						)

						depKey := dep.Name
						if dep.Alias != "" {
							depKey = dep.Alias
						}
						dependencySchema := dependencyResult.Schema.WithDefinitionPrefix(depKey)

						if len(dependencySchema.Definitions) > 0 {
							if result.Schema.Definitions == nil {
								result.Schema.Definitions = make(map[string]*schema.Schema)
							}
							for name, definition := range dependencySchema.Definitions {
								if _, exists := result.Schema.Definitions[name]; exists {
									log.Warnf("Definition %q from dependency %s conflicts with parent chart %s; keeping parent's definition", name, dep.Name, result.Chart.Name)
								} else {
									result.Schema.Definitions[name] = definition
								}
							}
						}

						// Process import-values first (before regular dependency nesting)
						importedProps := processImportValues(
							&result.Schema,
							dependencySchema,
							dep,
							result.Chart.Name,
						)

						// Check if this is a library chart
						if dependencyResult.Chart.Type == "library" {
							// For library charts, merge properties directly into parent schema
							log.Debugf("Merging library chart %s properties into parent chart %s at top level", dep.Name, result.Chart.Name)
							mergeSchemaProperties(
								&result.Schema,
								dependencySchema,
								importedProps,
								fmt.Sprintf("library chart %s", dep.Name),
								fmt.Sprintf("parent chart %s", result.Chart.Name),
							)
						} else {
							// Helm retains nested dependency values even when import-values is used.
							// Properties can be shared when no definitions need rebasing. Clearing required
							// flags is idempotent, and TopoSort writes the dependency before its parents.
							depSchema := schema.Schema{
								Type:                 []string{"object"},
								Title:                dep.Name,
								Description:          dependencyResult.Chart.Description,
								Properties:           dependencySchema.Properties,
								AdditionalProperties: dependencySchema.AdditionalProperties,
								PatternProperties:    dependencySchema.PatternProperties,
							}
							for _, condition := range strings.Split(dep.Condition, ",") {
								if strings.TrimSpace(condition) == depKey {
									depSchema.Type = []string{"object", "boolean"}
									break
								}
							}
							depSchema.DisableRequiredProperties()

							if result.Schema.Properties == nil {
								result.Schema.Properties = make(map[string]*schema.Schema)
							}
							if dep.Alias != "" {
								result.Schema.Properties[dep.Alias] = &depSchema
							} else {
								result.Schema.Properties[dep.Name] = &depSchema
							}
						}

					} else {
						log.Warnf("Dependency (%s->%s) specified but no schema found. If you want to create jsonschemas for external dependencies, you need to run helm dep up", result.Chart.Name, dep.Name)
					}
				} else {
					log.Warnf("Dependency without name found (checkout %s).", result.ChartPath)
				}
			}
		}

		chartIDToResult[resultID] = result

		// Handle skip-dependencies-schema-validation flag
		if skipDepsSchemaValidation && !noDeps {
			// Collect dependency names using helper function
			depNames := getDependencyNames(result.Chart.Dependencies, dependenciesFilterMap)

			// Remove dependency names from required properties
			oldRequired := result.Schema.Required.Strings
			var newRequired []string
			for _, n := range oldRequired {
				if !slices.Contains(depNames, n) {
					newRequired = append(newRequired, n)
				}
			}
			result.Schema.Required.Strings = newRequired

			// Set additionalProperties to true for dependency schemas
			for _, depName := range depNames {
				if prop, ok := result.Schema.Properties[depName]; ok && prop != nil {
					log.Debugf("Setting additionalProperties to true for dependency %s in chart %s", depName, result.Chart.Name)
					additionalPropsTrue := true
					prop.AdditionalProperties = &additionalPropsTrue
				}
			}
		}

		// Hoist all nested definitions to the root level so $ref pointers resolve correctly
		result.Schema.HoistDefinitions()

		// Skip writing output for dependency charts with pre-existing schema files
		if result.PreExistingSchema {
			log.Debugf("Skipping output for dependency chart %s: using pre-existing schema", result.Chart.Name)
			continue
		}

		jsonStr, err := result.Schema.ToJson()
		if err != nil {
			log.Errorf("Failed to serialize schema for chart %s: %s", result.Chart.Name, err)
			foundErrors = true
			continue
		}

		if appendNewline {
			jsonStr = append(jsonStr, '\n')
		}

		// Compile the final merged schema against Draft 7 to catch structurally
		// invalid output and broken internal $refs. External refs are stubbed so
		// compilation stays hermetic.
		compiled, err := compileFinalSchema(jsonStr)
		if err != nil {
			log.Errorf("Generated schema for chart %s is invalid: %s", result.Chart.Name, err)
			foundErrors = true
			continue
		}

		if validateValues {
			violations, err := valuesViolations(compiled, result.Values)
			if err != nil {
				log.Errorf("Failed to validate values of chart %s (%s): %s", result.Chart.Name, result.ChartPath, err)
				valuesInvalid = true
			} else if len(violations) > 0 {
				log.Errorf("Values of chart %s (%s) merged from [%s] violate the generated schema:\n  %s", result.Chart.Name, result.ChartPath, strings.Join(result.ValuesPaths, ", "), strings.Join(violations, "\n  "))
				valuesInvalid = true
			}
		}

		outputs = append(outputs, finalSchemaOutput{result: result, resultID: resultID, jsonStr: jsonStr})
	}
	if valuesInvalid {
		return errors.New("values do not satisfy the generated schema; no files were written")
	}

	for _, output := range outputs {
		result, resultID, jsonStr := output.result, output.resultID, output.jsonStr
		if check {
			// Archived charts only have temporary generated output; changes to their
			// schemas are checked through the persistent parent schema instead.
			if graph.Charts[resultID].Archived {
				continue
			}
			chartBasePath := filepath.Dir(result.ChartPath)
			existing, err := os.ReadFile(filepath.Join(chartBasePath, outFile))
			if err != nil || !bytes.Equal(existing, jsonStr) {
				log.Errorf("Schema for chart %s is stale (or missing): %s", result.Chart.Name, filepath.Join(chartBasePath, outFile))
				staleFound = true
			}
		} else if dryRun {
			log.Infof("Printing jsonschema for %s chart (%s)", result.Chart.Name, result.ChartPath)
			if appendNewline {
				fmt.Printf("%s", jsonStr)
			} else {
				fmt.Printf("%s\n", jsonStr)
			}
		} else {
			chartBasePath := filepath.Dir(result.ChartPath)
			if result.SchemaReference != "" {
				if err := util.PrefixFirstYamlDocument(result.SchemaReference, result.ValuesPath); err != nil {
					log.Errorf("Failed to add schema reference to %s for chart %s: %s", result.ValuesPath, result.Chart.Name, err)
					foundErrors = true
					continue
				}
			}
			if err := os.WriteFile(filepath.Join(chartBasePath, outFile), jsonStr, 0o644); err != nil {
				log.Errorf("Failed to write %s for chart %s: %s", outFile, result.Chart.Name, err)
				foundErrors = true
				continue
			}
		}
	}
	if foundErrors {
		return errors.New("some errors were found")
	}
	if staleFound {
		return errors.New("schema files are not up-to-date, run helm-schema to regenerate")
	}
	return nil
}

func main() {
	command, err := newCommand(exec)
	if err != nil {
		log.Errorf("Failed to create the CLI commander: %s", err)
		os.Exit(1)
	}

	if err := command.Execute(); err != nil {
		log.Errorf("Execution error: %s", err)
		os.Exit(1)
	}
}

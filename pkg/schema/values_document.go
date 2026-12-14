package schema

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"

	"gopkg.in/yaml.v3"
)

// parseValuesDocument parses one values file into a merge-ready YAML document.
// Empty, comment-only, and top-level null files become empty mappings. The
// returned tree contains no aliases or merge keys.
func parseValuesDocument(path string, content []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))

	var document yaml.Node
	if err := decoder.Decode(&document); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid YAML in values file %s: %w", path, err)
	}

	for {
		var additionalDocument yaml.Node
		err := decoder.Decode(&additionalDocument)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid YAML in values file %s: %w", path, err)
		}
		if !isEmptyYAMLDocument(&additionalDocument) {
			return nil, fmt.Errorf("values file %s contains an additional YAML document at line %d; values files must contain exactly one document", path, additionalDocument.Line)
		}
	}

	normalized := normalizeEmptyValuesDocument(&document)
	root := normalized.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("values file %s must contain a mapping at the root, found %s at line %d, column %d", path, yamlNodeKindName(root.Kind), root.Line, root.Column)
	}

	// Decoding detects duplicate keys and self-referencing aliases before any
	// recursive traversal of the node tree.
	var decoded any
	if err := normalized.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("invalid values file %s: %w", path, err)
	}

	resolved, err := resolveYAMLMergeKeys(normalized)
	if err != nil {
		return nil, fmt.Errorf("invalid values file %s: %w", path, err)
	}
	return resolved, nil
}

// isEmptyYAMLDocument reports whether a document has no content, as produced
// by a trailing "---" separator.
func isEmptyYAMLDocument(document *yaml.Node) bool {
	if len(document.Content) == 0 {
		return true
	}
	root := document.Content[0]
	return root.Kind == yaml.ScalarNode && root.Tag == nullTag && root.Value == "" && root.Style == 0
}

// resolveYAMLMergeKeys returns a copy of node with aliases replaced by their
// targets and merge keys expanded, using the precedence of expandedMappingContent.
func resolveYAMLMergeKeys(node *yaml.Node) (*yaml.Node, error) {
	resolved := make(map[*yaml.Node]*yaml.Node)
	active := make(map[*yaml.Node]bool)

	var resolve func(*yaml.Node) (*yaml.Node, error)
	resolve = func(current *yaml.Node) (*yaml.Node, error) {
		if current.Kind == yaml.AliasNode {
			if current.Alias == nil {
				return nil, fmt.Errorf("unknown alias %q at line %d", current.Value, current.Line)
			}
			return resolve(current.Alias)
		}
		if done, ok := resolved[current]; ok {
			return done, nil
		}
		if active[current] {
			return nil, fmt.Errorf("recursive YAML alias at line %d, column %d", current.Line, current.Column)
		}
		active[current] = true
		defer delete(active, current)

		content := current.Content
		if current.Kind == yaml.MappingNode {
			expanded, err := expandedMappingContent(current)
			if err != nil {
				return nil, err
			}
			content = expanded
		}

		copied := *current
		copied.Content = nil
		for _, child := range content {
			resolvedChild, err := resolve(child)
			if err != nil {
				return nil, err
			}
			copied.Content = append(copied.Content, resolvedChild)
		}
		resolved[current] = &copied
		return &copied, nil
	}

	return resolve(node)
}

// yamlNodeToJSONValue converts parsed values into the JSON data model used for
// schema validation: mappings become objects with string keys and timestamps
// stay strings, as Helm reads values through JSON.
func yamlNodeToJSONValue(node *yaml.Node) (any, error) {
	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) == 0 {
			return map[string]any{}, nil
		}
		return yamlNodeToJSONValue(node.Content[0])
	case yaml.AliasNode:
		return yamlNodeToJSONValue(node.Alias)
	case yaml.MappingNode:
		content, err := expandedMappingContent(node)
		if err != nil {
			return nil, err
		}
		object := make(map[string]any, len(content)/2)
		for i := 0; i+1 < len(content); i += 2 {
			value, err := yamlNodeToJSONValue(content[i+1])
			if err != nil {
				return nil, err
			}
			object[content[i].Value] = value
		}
		return object, nil
	case yaml.SequenceNode:
		array := make([]any, 0, len(node.Content))
		for _, item := range node.Content {
			value, err := yamlNodeToJSONValue(item)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		return array, nil
	case yaml.ScalarNode:
		if node.Tag == timestampTag {
			return node.Value, nil
		}
		var value any
		if err := node.Decode(&value); err != nil {
			return nil, fmt.Errorf("failed to decode value at line %d, column %d: %w", node.Line, node.Column, err)
		}
		if number, ok := value.(float64); ok && (math.IsInf(number, 0) || math.IsNaN(number)) {
			return nil, fmt.Errorf("value %q at line %d, column %d cannot be represented in JSON", node.Value, node.Line, node.Column)
		}
		return value, nil
	}
	return nil, fmt.Errorf("unsupported YAML node kind %s at line %d, column %d", yamlNodeKindName(node.Kind), node.Line, node.Column)
}

func yamlNodeKindName(kind yaml.Kind) string {
	switch kind {
	case yaml.DocumentNode:
		return "document"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "mapping"
	case yaml.ScalarNode:
		return "scalar"
	case yaml.AliasNode:
		return "alias"
	}
	return fmt.Sprintf("unknown node kind %d", kind)
}

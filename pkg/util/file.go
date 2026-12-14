package util

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReadFileAndFixNewline reads the content of a io.Reader and replaces \r\n with \n
func ReadFileAndFixNewline(reader io.Reader) ([]byte, error) {
	content, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return []byte(strings.ReplaceAll(string(content), "\r\n", "\n")), nil
}

func appendAndNL(to, from *[]byte) {
	if from != nil {
		*to = append(*to, *from...)
	}
	*to = append(*to, '\n')
}

func appendAndNLStr(to *[]byte, from string) {
	*to = append(*to, from...)
	*to = append(*to, '\n')
}

// PrefixFirstYamlDocument inserts a line to the beginning of the first YAML document in a file having content
func PrefixFirstYamlDocument(line, file string) error {
	fileInfo, err := os.Stat(file)
	if err != nil {
		return err
	}
	perm := fileInfo.Mode().Perm()
	content, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return os.WriteFile(file, PrefixFirstYamlDocumentContent(line, content), perm)
}

// PrefixFirstYamlDocumentContent returns content with line inserted at the beginning of its first YAML document
func PrefixFirstYamlDocumentContent(line string, content []byte) []byte {
	eol := "\n"
	if len(content) >= 2 && content[len(content)-2] == '\r' && content[len(content)-1] == '\n' {
		eol = "\r\n"
	}

	// put line directly below YAML document_start if it exists and nothing is preceding it
	documentStart := "---" + eol
	if strings.HasPrefix(string(content), documentStart) {
		content = content[len(documentStart):]
		line = documentStart + line
	}

	return []byte(line + eol + string(content))
}

// RemoveCommentsFromYaml tries to remove comments if they contain valid yaml
func RemoveCommentsFromYaml(reader io.Reader) ([]byte, error) {
	result := make([]byte, 0)
	buff := make([]byte, 0)
	content, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read YAML while removing comments: %w", err)
	}

	commentMatcher := regexp.MustCompile(`^\s*#\s*`)
	// Capture indentation and comment marker separately
	// Group 1: indentation (spaces/tabs before #)
	// Group 2: comment marker (# and following space)
	commentYamlMapMatcher := regexp.MustCompile(`^(\s*)(#\s*)([^:]+:.*)$`)
	schemaMatcher := regexp.MustCompile(`^\s*#\s@schema\s*`)

	var line string
	var inCode, inSchema bool
	var unknownYaml interface{}

	for remaining := string(content); remaining != ""; {
		line, remaining, _ = strings.Cut(remaining, "\n")
		line = strings.TrimSuffix(line, "\r")

		// If the line is empty and we are parsing a block of potential yaml,
		// the parsed block of yaml is "finished" and should be added to the
		// result
		if line == "" && inCode {
			appendAndNL(&result, &buff)
			appendAndNLStr(&result, line)
			// reset
			inCode = false
			buff = make([]byte, 0)
			continue
		}

		// Line contains @schema
		// The following lines will be added to result
		if schemaMatcher.Match([]byte(line)) {
			inSchema = !inSchema
			appendAndNLStr(&result, line)
			continue
		}

		// Inside a @schema block
		if inSchema {
			appendAndNLStr(&result, line)
			continue
		}

		var indentation string
		var commentMarkerLen int

		// Havent found a potential yaml block yet
		if !inCode {
			if matches := commentYamlMapMatcher.FindStringSubmatch(line); matches != nil {
				indentation = matches[1]           // Just the leading whitespace
				commentMarkerLen = len(matches[2]) // Just "# " (typically 2 chars)
				inCode = true
			}
		}

		// Try if this line is valid yaml
		if inCode {
			if commentMatcher.Match([]byte(line)) {
				// Strip the commet away
				strippedLine := indentation + line[len(indentation)+commentMarkerLen:]
				// add it to the already parsed valid yaml
				appendAndNLStr(&buff, strippedLine)
				// check if the new block is still valid yaml
				err := yaml.Unmarshal(buff, &unknownYaml)
				if err != nil {
					// Invalid yaml found,
					// Remove the stripped line again
					buff = buff[:len(buff)-len(strippedLine)-1]
					// and add the commented line instead
					appendAndNLStr(&buff, line)
				}
				// its still valid yaml
				continue
			}

			// FIX: Line is NOT a comment - we've exited the commented block
			// Flush the buffer to result and reset state
			if len(buff) > 0 {
				appendAndNL(&result, &buff)
				buff = make([]byte, 0)
			}
			inCode = false

			// If the line is not a comment it must be yaml
			appendAndNLStr(&buff, line)
			continue
		}
		// line is valid yaml
		appendAndNLStr(&result, line)
	}

	if len(buff) > 0 {
		appendAndNL(&result, &buff)
	}

	return result, nil
}

// IsRelativeFile checks if the given string is a relative path to a file
func IsRelativeFile(root, relPath string) (string, error) {
	if relPath == "" {
		return "", errors.New("path is empty")
	}

	if !filepath.IsAbs(relPath) {
		resolvedPath := filepath.Join(filepath.Dir(root), relPath)
		fileInfo, err := os.Stat(resolvedPath)
		if err != nil {
			return resolvedPath, err
		}
		if fileInfo.IsDir() {
			return resolvedPath, fmt.Errorf("path is a directory: %s", resolvedPath)
		}

		return resolvedPath, nil
	}

	return "", errors.New("path is absolute")
}

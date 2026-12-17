// Copyright 2026 Redpanda Data, Inc.

package config

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/redpanda-data/benthos/v4/internal/docs"
)

var (
	envRegex        = regexp.MustCompile(`\${[0-9A-Za-z_.]+(:((\${[^}]+})|[^}])*)?(?:\|[0-9A-Za-z]+)?}`)
	escapedEnvRegex = regexp.MustCompile(`\${({[0-9A-Za-z_.]+(:((\${[^}]+})|[^}])*)?})}`)
)

// lineBreakReplacer replaces each character that YAML reads as a line break
// with its escape in a double quoted YAML string. A substituted value with a
// line break could otherwise end the line it is on and add config of its own.
var lineBreakReplacer = strings.NewReplacer(
	"\n", `\n`,
	"\r", `\r`,
	"\u0085", `\N`,
	"\u2028", `\L`,
	"\u2029", `\P`,
)

// ErrMissingEnvVars is returned when attempting environment variable
// interpolations where the referenced environment variables are missing.
type ErrMissingEnvVars struct {
	Variables []string

	// Our best attempt at parsing the config that's missing variables by simply
	// inserting an empty string. There's a good chance this is still a valid
	// config! :)
	BestAttempt []byte
}

// Error returns a rather sweet error message.
func (e *ErrMissingEnvVars) Error() string {
	// TODO: Deduplicate the variables as they might be repeated.
	return fmt.Sprintf("required environment variables were not set: %v", e.Variables)
}

// ReplaceEnvVariables will search a blob of data for the pattern
// `${FOO:bar|func}`, where `FOO` is an environment
// variable name, `bar` is an optional default value and `func` is an optional
// transform function. The `bar` section (including the colon) can be omitted if
// there is no appropriate default value for the field. The `func` section
// (including the pipe) can be omitted if no transformation is required.
//
// For each aforementioned pattern found in the blob, the contents of the
// respective environment variable will be read and, optionally, transformed,
// and will replace the pattern. If the environment variable is empty or does
// not exist then either the default value is used or the field will be left
// empty.
func (r *Reader) ReplaceEnvVariables(ctx context.Context, inBytes []byte) (replaced []byte, err error) {
	var missingVarsErr ErrMissingEnvVars

	var errs []error
	replaced = envRegex.ReplaceAllFunc(inBytes, func(content []byte) []byte {
		var value string
		var ok bool
		if len(content) > 3 {
			var name, funcName string
			if colonIndex := bytes.IndexByte(content, ':'); colonIndex == -1 {
				envVarSpecifier := content[2 : len(content)-1]

				varName := envVarSpecifier
				if pipeIndex := bytes.LastIndex(envVarSpecifier, []byte{'|'}); pipeIndex != -1 {
					varName = envVarSpecifier[:pipeIndex]
					funcName = string(envVarSpecifier[pipeIndex+1:])
				}

				name = string(varName)
				if value, ok = r.envLookupFunc(ctx, name); !ok {
					missingVarsErr.Variables = append(missingVarsErr.Variables, string(varName))
				}
			} else {
				varName := content[2:colonIndex]
				remaining := content[colonIndex+1 : len(content)-1]
				defaultVal := remaining
				if pipeIndex := bytes.LastIndex(remaining, []byte{'|'}); pipeIndex != -1 {
					defaultVal = remaining[:pipeIndex]
					funcName = string(remaining[pipeIndex+1:])
				}

				name = string(varName)
				value, _ = r.envLookupFunc(ctx, name)
				if value == "" {
					value = string(defaultVal)
				}
			}

			var err error
			switch funcName {
			case "base64decode":
				var decoded []byte
				if decoded, err = base64.StdEncoding.DecodeString(value); err != nil {
					err = fmt.Errorf("failed to decode base64-encoded env var: %s", err)
				} else {
					value = string(decoded)
				}
			default:
				if funcName != "" {
					err = fmt.Errorf("unknown env var decode function: %s", funcName)
				}
			}
			// The line breaks are found one value at a time. Bytes that are
			// not a character on their own could make one up with the bytes
			// of the value next to them.
			if err == nil && !utf8.ValidString(value) {
				err = fmt.Errorf("value of env var %s is not valid UTF-8", name)
			}
			if err != nil {
				errs = append(errs, err)
			}

			// A carriage return at the end of a value comes from a file
			// with CRLF line ends. In a field with no quotes its escape
			// would stay as text, so it is removed.
			value = lineBreakReplacer.Replace(strings.TrimRight(value, "\r"))
		}
		return []byte(value)
	})
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	replaced = escapedEnvRegex.ReplaceAll(replaced, []byte("$$$1"))

	if len(missingVarsErr.Variables) > 0 {
		missingVarsErr.BestAttempt = replaced
		err = &missingVarsErr
		replaced = nil
	}
	return
}

// UnresolvedRawSource decodes the raw source of a config from its bytes as
// they were before the environment variable interpolations were replaced, so
// that the values of environment variables are not kept in it. The raw source
// of a config is what APIs return to show the config, and the value of an
// environment variable can be a secret in a field that is not marked as one.
//
// When the bytes cannot be decoded without the replacement, resolved, the
// raw source decoded after the replacement, is returned instead.
func UnresolvedRawSource(rawBytes []byte, resolved any) any {
	node, err := docs.UnmarshalYAML(rawBytes)
	if err != nil {
		return resolved
	}
	var rawSource any
	if err := node.Decode(&rawSource); err != nil {
		return resolved
	}
	return rawSource
}

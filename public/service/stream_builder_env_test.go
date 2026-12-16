// Copyright 2026 Redpanda Data, Inc.

package service_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	_ "github.com/redpanda-data/benthos/v4/public/components/pure"
	"github.com/redpanda-data/benthos/v4/public/service"
)

// buildWithEnvVar builds a config with the given text for the message of its
// log processor, in which ${SECRET} gets the given value. It returns the
// message and the output of the config that was built.
func buildWithEnvVar(t *testing.T, message, value string) (string, map[string]any, error) {
	t.Helper()

	b := service.NewStreamBuilder()
	b.SetEnvVarLookupFunc(func(string) (string, bool) {
		return value, true
	})
	err := b.SetYAML(`
input:
  generate:
    count: 1
    mapping: 'root = "a"'
pipeline:
  processors:
    - log:
        message: ` + message + `
output:
  drop: {}
`)
	if err != nil {
		return "", nil, err
	}
	built, err := b.AsYAML()
	require.NoError(t, err)

	var got struct {
		Pipeline struct {
			Processors []struct {
				Log struct {
					Message string `yaml:"message"`
				} `yaml:"log"`
			} `yaml:"processors"`
		} `yaml:"pipeline"`
		Output map[string]any `yaml:"output"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(built), &got))
	require.Len(t, got.Pipeline.Processors, 1)
	return got.Pipeline.Processors[0].Log.Message, got.Output, nil
}

// TestEnvVarValueCannotAddConfig substitutes a value that closes its quoted
// string and carries on with config of its own, which replaces the output.
// With the line breaks escaped the config does not parse.
func TestEnvVarValueCannotAddConfig(t *testing.T) {
	lines := []string{
		`x"`,
		`output:`,
		`  reject: injected`,
		`logger:`,
		`  static_fields:`,
		`    a: "y`,
	}

	for name, lineBreak := range map[string]string{
		"line feed":           "\n",
		"carriage return":     "\r",
		"next line":           "\u0085",
		"line separator":      " ",
		"paragraph separator": " ",
	} {
		value := strings.Join(lines, lineBreak)

		t.Run(name, func(t *testing.T) {
			_, _, err := buildWithEnvVar(t, `"${SECRET}"`, value)
			require.Error(t, err)
		})
		t.Run(name+", base64 decoded", func(t *testing.T) {
			_, _, err := buildWithEnvVar(t, `"${SECRET|base64decode}"`, base64.StdEncoding.EncodeToString([]byte(value)))
			require.Error(t, err)
		})
	}
}

// TestEnvVarValueInField records what a field reads back for a value with
// line breaks, for each way the field can be written.
func TestEnvVarValueInField(t *testing.T) {
	const (
		unquoted     = `${SECRET}`
		singleQuoted = `'${SECRET}'`
		doubleQuoted = `"${SECRET}"`
		block        = "|\n          ${SECRET}"
		decoded      = `"${SECRET|base64decode}"`
	)
	encoded := base64.StdEncoding.EncodeToString([]byte("first half of the value"))

	tests := []struct {
		name    string
		message string
		value   string
		want    string
	}{
		{name: "carriage return at the end, unquoted", message: unquoted, value: "abc\r", want: "abc"},
		{name: "carriage return at the end, single quoted", message: singleQuoted, value: "abc\r", want: "abc"},
		{name: "carriage return at the end, double quoted", message: doubleQuoted, value: "abc\r", want: "abc"},
		{name: "carriage return at the end, block", message: block, value: "abc\r", want: "abc\n"},
		{name: "carriage return inside, double quoted", message: doubleQuoted, value: "a\rb: c", want: "a\rb: c"},
		{name: "CRLF line ends, double quoted", message: doubleQuoted, value: "a\r\nb\r\n", want: "a\r\nb\r\n"},
		// An escape is only an escape in a double quoted string.
		{name: "carriage return inside, unquoted", message: unquoted, value: "a\rb", want: `a\rb`},
		{name: "CRLF line ends, unquoted", message: unquoted, value: "a\r\nb", want: `a\r\nb`},
		{name: "CRLF line ends, single quoted", message: singleQuoted, value: "a\r\nb", want: `a\r\nb`},
		{name: "next line, double quoted", message: doubleQuoted, value: "a\u0085b: c", want: "a\u0085b: c"},
		{name: "line separator, double quoted", message: doubleQuoted, value: "a b: c", want: "a b: c"},
		{name: "paragraph separator, double quoted", message: doubleQuoted, value: "a b: c", want: "a b: c"},
		{name: "line separator, unquoted", message: unquoted, value: "a b", want: `a\Lb`},
		{name: "line separator, single quoted", message: singleQuoted, value: "a b", want: `a\Lb`},
		{name: "base64 with CRLF line ends is decoded", message: decoded, value: encoded[:16] + "\r\n" + encoded[16:] + "\r\n", want: "first half of the value"},
		{name: "decoded value with CRLF line ends", message: decoded, value: base64.StdEncoding.EncodeToString([]byte("a\r\nb: c\r\n")), want: "a\r\nb: c\r\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, output, err := buildWithEnvVar(t, test.message, test.value)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			assert.Contains(t, output, "drop")
		})
	}
}

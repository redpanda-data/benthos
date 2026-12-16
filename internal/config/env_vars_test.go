// Copyright 2026 Redpanda Data, Inc.

package config

import (
	"context"
	"encoding/base64"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnvSwapping(t *testing.T) {
	envFn := func(s string) (string, bool) {
		switch s {
		case "BENTHOS_TEST_FOO":
			return "", true
		case "BENTHOS.TEST.FOO":
			return "testfoo", true
		case "BENTHOS.TEST.BAR":
			return "test\nbar", true
		case "BENTHOS.TEST.B64":
			return "Zm9vYmFy", true
		case "BENTHOS.TEST.HALF.A":
			// The two halves of U+0085.
			return "\xc2", true
		case "BENTHOS.TEST.HALF.B":
			return "\x85", true
		case "BENTHOS.TEST.B64INVALID":
			// Decodes to the byte 0xc2.
			return "wg==", true
		case "BENTHOS.TEST.CR":
			return "test\rbar\r", true
		case "BENTHOS.TEST.CRLF":
			return "test\r\nbar\r\n", true
		case "BENTHOS.TEST.UNICODE":
			return "a\u0085b\u2028c\u2029d", true
		case "BENTHOS.TEST.B64CRLF":
			// The base64 text itself has CRLF line ends.
			return "Zm9v\r\nYmFy\r\n", true
		case "BENTHOS.TEST.B64BREAKS":
			// Decodes to "a\rb\nc\u2028d".
			return "YQ1iCmPigKhk", true
		}
		return "", false
	}

	tests := map[string]struct {
		result      string
		errContains string
	}{
		"foo ${DOES_NOT_EXIST:} baz":                         {result: "foo  baz"},
		"${DOES_NOT_EXIST:}":                                 {result: ""},
		"${BENTHOS_TEST_FOO:}":                               {result: ""},
		"${BENTHOS.TEST.FOO:}":                               {result: "testfoo"},
		"foo ${BENTHOS_TEST_FOO:bar} baz":                    {result: "foo bar baz"},
		"foo ${BENTHOS.TEST.FOO:bar} baz":                    {result: "foo testfoo baz"},
		"foo ${BENTHOS.TEST.FOO} baz":                        {result: "foo testfoo baz"},
		"foo ${BENTHOS_TEST_FOO:http://bar.com} baz":         {result: "foo http://bar.com baz"},
		"foo ${BENTHOS_TEST_FOO:http://bar.com?wat=nuh} baz": {result: "foo http://bar.com?wat=nuh baz"},
		"foo ${BENTHOS_TEST_FOO:http://bar.com#wat} baz":     {result: "foo http://bar.com#wat baz"},
		"foo ${BENTHOS_TEST_FOO:tcp://*:2020} baz":           {result: "foo tcp://*:2020 baz"},
		"foo ${BENTHOS_TEST_FOO:bar} http://bar.com baz":     {result: "foo bar http://bar.com baz"},
		"foo ${BENTHOS_TEST_FOO} http://bar.com baz":         {result: "foo  http://bar.com baz"},
		"foo ${BENTHOS_TEST_FOO:wat@nuh.com} baz":            {result: "foo wat@nuh.com baz"},
		"foo ${} baz":                                                              {result: "foo ${} baz"},
		"foo ${BENTHOS_TEST_FOO:foo,bar} baz":                                      {result: "foo foo,bar baz"},
		"foo ${BENTHOS_TEST_FOO} baz":                                              {result: "foo  baz"},
		"foo ${BENTHOS_TEST_FOO:${!metadata:foo}} baz":                             {result: "foo ${!metadata:foo} baz"},
		"foo ${BENTHOS_TEST_FOO:${!metadata:foo}${!metadata:bar}} baz":             {result: "foo ${!metadata:foo}${!metadata:bar} baz"},
		"foo ${BENTHOS_TEST_FOO:${!count:foo}-${!timestamp_unix_nano}.tar.gz} baz": {result: "foo ${!count:foo}-${!timestamp_unix_nano}.tar.gz baz"},
		"foo ${{BENTHOS_TEST_FOO:bar}} baz":                                        {result: "foo ${BENTHOS_TEST_FOO:bar} baz"},
		"foo ${{BENTHOS_TEST_FOO}} baz":                                            {result: "foo ${BENTHOS_TEST_FOO} baz"},
		"foo ${BENTHOS.TEST.BAR} baz":                                              {result: "foo test\\nbar baz"},
		"foo ${BENTHOS_TEST_THIS_DOESNT_EXIST_LOL} baz":                            {errContains: "required environment variables were not set: [BENTHOS_TEST_THIS_DOESNT_EXIST_LOL]"},
		"foo ${BENTHOS_TEST_NOPE_A} baz ${BENTHOS_TEST_NOPE_B} buz":                {errContains: "required environment variables were not set: [BENTHOS_TEST_NOPE_A BENTHOS_TEST_NOPE_B]"},
		"foo ${DOES_NOT_EXIST::} baz":                                              {result: "foo : baz"},
		`${DOES_NOT_EXIST:${BENTHOS.TEST}}`:                                        {result: "${BENTHOS.TEST}"},
		`${BENTHOS.TEST.B64|base64decode}`:                                         {result: "foobar"},
		"foo ${BENTHOS.TEST.HALF.A}${BENTHOS.TEST.HALF.B} baz":                     {errContains: "value of env var BENTHOS.TEST.HALF.A is not valid UTF-8"},
		`${BENTHOS.TEST.B64INVALID|base64decode}`:                                  {errContains: "value of env var BENTHOS.TEST.B64INVALID is not valid UTF-8"},
		"foo ${BENTHOS.TEST.CR} baz":                                               {result: `foo test\rbar baz`},
		"foo ${BENTHOS.TEST.CRLF} baz":                                             {result: `foo test\r\nbar\r\n baz`},
		"foo ${BENTHOS.TEST.UNICODE} baz":                                          {result: `foo a\Nb\Lc\Pd baz`},
		`${BENTHOS.TEST.B64CRLF|base64decode}`:                                     {result: "foobar"},
		`${BENTHOS.TEST.B64BREAKS|base64decode}`:                                   {result: `a\rb\nc\Ld`},
		`${BENTHOS.TEST.B64:foo|base64decode}`:                                     {result: "foobar"},
		`${BENTHOS.TEST.B64:|base64decode}`:                                        {result: "foobar"},
		`${BENTHOS.TEST.B64:foo|bar|base64decode}`:                                 {result: "foobar"},
		`${BENTHOS.TEST.B64|lolwut}`:                                               {errContains: "unknown env var decode function: lolwut"},
		`${DOES_NOT_EXIST:|kaboom|base64decode}`:                                   {errContains: "failed to decode base64-encoded env var: illegal base64 data at input byte 0"},
		`${BENTHOS.TEST.B64:ignoreme|base64decode}`:                                {result: "foobar"},
		`${DOES_NOT_EXIST:Zm9vYmFy|base64decode}`:                                  {result: "foobar"},
	}

	for in, exp := range tests {
		r := NewReader("", nil, OptUseEnvLookupFunc(func(ctx context.Context, s string) (string, bool) {
			return envFn(s)
		}))
		out, err := r.ReplaceEnvVariables(t.Context(), []byte(in))
		if exp.errContains != "" {
			require.Error(t, err)
			assert.Contains(t, err.Error(), exp.errContains)
		} else {
			require.NoError(t, err)
			assert.Equal(t, exp.result, string(out))
		}
	}
}

func TestEnvLookupOverrides(t *testing.T) {
	// Stands in for the OS environment that the overrides layer on top of.
	underlying := func(_ context.Context, s string) (string, bool) {
		switch s {
		case "BASE_ONLY":
			return "base-value", true
		case "SHADOWED":
			return "base-value", true
		}
		return "", false
	}

	tests := map[string]struct {
		overrides   map[string]string
		result      string
		errContains string
	}{
		"an override supplies a var the underlying lookup lacks": {
			overrides: map[string]string{"OVERRIDE_ONLY": "override-value"},
			result:    "override-value",
		},
		"an override takes precedence over the underlying lookup": {
			overrides: map[string]string{"SHADOWED": "override-value"},
			result:    "override-value",
		},
		"a var absent from the overrides falls through": {
			overrides: map[string]string{"UNRELATED": "override-value"},
			result:    "base-value",
		},
		"a default still applies to a var absent from both": {
			overrides: map[string]string{"UNRELATED": "override-value"},
			result:    "default-value",
		},
		"an escape is left alone alongside an override": {
			overrides: map[string]string{"UNRELATED": "override-value"},
			result:    "${SHADOWED}",
		},
		"a var absent from both is still an error": {
			overrides:   map[string]string{"UNRELATED": "override-value"},
			errContains: "required environment variables were not set: [NOWHERE]",
		},
	}

	inputs := map[string]string{
		"an override supplies a var the underlying lookup lacks":  "${OVERRIDE_ONLY}",
		"an override takes precedence over the underlying lookup": "${SHADOWED}",
		"a var absent from the overrides falls through":           "${BASE_ONLY}",
		"a default still applies to a var absent from both":       "${NOT_SET_ANYWHERE:default-value}",
		"an escape is left alone alongside an override":           "${{SHADOWED}}",
		"a var absent from both is still an error":                "${NOWHERE}",
	}

	for name, exp := range tests {
		t.Run(name, func(t *testing.T) {
			r := NewReader("", nil,
				OptUseEnvLookupFunc(underlying),
				OptAddEnvLookupOverrides(exp.overrides),
			)
			out, err := r.ReplaceEnvVariables(t.Context(), []byte(inputs[name]))
			if exp.errContains != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), exp.errContains)
			} else {
				require.NoError(t, err)
				assert.Equal(t, exp.result, string(out))
			}
		})
	}
}

// FuzzEnvVarValueHasNoLineBreak checks that no values, plain or base64
// decoded, put a character that YAML reads as a line break into the config.
// The values sit next to each other, so the bytes of one could make up a line
// break with the bytes of the next.
func FuzzEnvVarValueHasNoLineBreak(f *testing.F) {
	for _, seed := range []string{
		"plain", "a\nb", "a\rb\r", "a\r\nb\r\n", "\r", "\r\r\n\r",
		"a\u0085b", "a\u2028b", "a\u2029b", "\\\r", "\\\n",
	} {
		f.Add(seed, seed)
	}
	f.Add("\xc2", "\x85")
	f.Add("\xe2", "\x80\xa8")
	f.Add("\xe2\x80", "\xa9")
	f.Fuzz(func(t *testing.T, a, b string) {
		rdr := NewReader("", nil, OptUseEnvLookupFunc(func(_ context.Context, name string) (string, bool) {
			switch name {
			case "A":
				return a, true
			case "B":
				return b, true
			case "ENCODED_A":
				return base64.StdEncoding.EncodeToString([]byte(a)), true
			case "ENCODED_B":
				return base64.StdEncoding.EncodeToString([]byte(b)), true
			}
			return "", false
		}))
		out, err := rdr.ReplaceEnvVariables(t.Context(), []byte("${A}${B}${ENCODED_A|base64decode}${ENCODED_B|base64decode}${MISSING:}${A}"))
		if !utf8.ValidString(a) || !utf8.ValidString(b) {
			require.ErrorContains(t, err, "is not valid UTF-8")
			return
		}
		require.NoError(t, err)
		for _, lineBreak := range []string{"\n", "\r", "\u0085", "\u2028", "\u2029"} {
			assert.NotContains(t, string(out), lineBreak)
		}
	})
}

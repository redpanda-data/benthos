// Copyright 2025 Redpanda Data, Inc.

package stream

import (
	"github.com/redpanda-data/benthos/v4/internal/component/buffer"
	"github.com/redpanda-data/benthos/v4/internal/component/input"
	"github.com/redpanda-data/benthos/v4/internal/component/output"
	"github.com/redpanda-data/benthos/v4/internal/docs"
	"github.com/redpanda-data/benthos/v4/internal/pipeline"
)

const (
	fieldInput    = "input"
	fieldBuffer   = "buffer"
	fieldPipeline = "pipeline"
	fieldOutput   = "output"
)

// Config is a configuration struct representing all four layers of a Benthos
// stream.
type Config struct {
	Input    input.Config    `yaml:"input"`
	Buffer   buffer.Config   `yaml:"buffer"`
	Pipeline pipeline.Config `yaml:"pipeline"`
	Output   output.Config   `yaml:"output"`

	rawSource      any
	resolvedSource any
}

// GetRawSource returns the stream config raw source.
func (c *Config) GetRawSource() any {
	return c.rawSource
}

// GetResolvedSource returns the raw source of the stream config with its
// environment variable interpolations replaced, which is the config the
// stream runs with. It is the raw source unless SetUnresolvedRawSource was
// called.
func (c *Config) GetResolvedSource() any {
	if c.resolvedSource != nil {
		return c.resolvedSource
	}
	return c.rawSource
}

// SetUnresolvedRawSource sets the raw source to the config as it was before
// its environment variable interpolations were replaced, and keeps the
// current raw source as the resolved source.
func (c *Config) SetUnresolvedRawSource(rawSource any) {
	if c.resolvedSource == nil {
		c.resolvedSource = c.rawSource
	}
	c.rawSource = rawSource
}

// FromParsed extracts the stream fields from the parsed config and returns a stream config.
func FromParsed(prov docs.Provider, pConf *docs.ParsedConfig, rawSource any) (conf Config, err error) {
	conf.rawSource = rawSource
	var v any
	if v, err = pConf.FieldAny(fieldInput); err != nil {
		return
	}
	if conf.Input, err = input.FromAny(prov, v); err != nil {
		return
	}

	if v, err = pConf.FieldAny(fieldBuffer); err != nil {
		return
	}
	if conf.Buffer, err = buffer.FromAny(prov, v); err != nil {
		return
	}

	if v, err = pConf.FieldAny(fieldPipeline); err != nil {
		return
	}
	if conf.Pipeline, err = pipeline.FromAny(prov, v); err != nil {
		return
	}

	if v, err = pConf.FieldAny(fieldOutput); err != nil {
		return
	}
	if conf.Output, err = output.FromAny(prov, v); err != nil {
		return
	}
	return
}

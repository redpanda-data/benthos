// Copyright 2025 Redpanda Data, Inc.

package pure

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/public/service"
)

func TestMemoryCache(t *testing.T) {
	defConf, err := memCacheConfig().ParseYAML(``, nil)
	require.NoError(t, err)

	c, err := newMemCacheFromConfig(defConf)
	require.NoError(t, err)

	ctx := t.Context()

	expErr := service.ErrKeyNotFound
	if _, act := c.Get(ctx, "foo"); act != expErr {
		t.Errorf("Wrong error returned: %v != %v", act, expErr)
	}

	if err = c.Set(ctx, "foo", []byte("1"), nil); err != nil {
		t.Error(err)
	}

	exp := "1"
	if act, err := c.Get(ctx, "foo"); err != nil {
		t.Error(err)
	} else if string(act) != exp {
		t.Errorf("Wrong result: %v != %v", string(act), exp)
	}

	if err = c.Add(ctx, "bar", []byte("2"), nil); err != nil {
		t.Error(err)
	}

	exp = "2"
	if act, err := c.Get(ctx, "bar"); err != nil {
		t.Error(err)
	} else if string(act) != exp {
		t.Errorf("Wrong result: %v != %v", string(act), exp)
	}

	expErr = service.ErrKeyAlreadyExists
	if act := c.Add(ctx, "foo", []byte("2"), nil); expErr != act {
		t.Errorf("Wrong error returned: %v != %v", act, expErr)
	}

	if err = c.Set(ctx, "foo", []byte("3"), nil); err != nil {
		t.Error(err)
	}

	exp = "3"
	if act, err := c.Get(ctx, "foo"); err != nil {
		t.Error(err)
	} else if string(act) != exp {
		t.Errorf("Wrong result: %v != %v", string(act), exp)
	}

	if err = c.Delete(ctx, "foo"); err != nil {
		t.Error(err)
	}

	if _, err = c.Get(ctx, "foo"); err != service.ErrKeyNotFound {
		t.Errorf("Wrong error returned: %v != %v", err, service.ErrKeyNotFound)
	}
}

func TestMemoryCacheCompaction(t *testing.T) {
	defConf, err := memCacheConfig().ParseYAML(`
default_ttl: 0s
compaction_interval: 1ns
`, nil)
	require.NoError(t, err)

	c, err := newMemCacheFromConfig(defConf)
	require.NoError(t, err)

	ctx := t.Context()

	_, err = c.Get(ctx, "foo")
	assert.Equal(t, service.ErrKeyNotFound, err)

	err = c.Set(ctx, "foo", []byte("1"), nil)
	require.NoError(t, err)

	_, err = c.Get(ctx, "foo")
	assert.Equal(t, service.ErrKeyNotFound, err)

	<-time.After(time.Millisecond * 50)

	// This should trigger compaction.
	err = c.Add(ctx, "bar", []byte("2"), nil)
	require.NoError(t, err)

	_, err = c.Get(ctx, "bar")
	assert.Equal(t, service.ErrKeyNotFound, err)
}

func TestMemoryCacheInitValues(t *testing.T) {
	defConf, err := memCacheConfig().ParseYAML(`
default_ttl: 0s
compaction_interval: ""
init_values:
  foo: bar
  foo2: bar2
`, nil)
	require.NoError(t, err)

	c, err := newMemCacheFromConfig(defConf)
	require.NoError(t, err)

	ctx := t.Context()

	exp := "bar"
	if act, err := c.Get(ctx, "foo"); err != nil {
		t.Error(err)
	} else if string(act) != exp {
		t.Errorf("Wrong result: %v != %v", string(act), exp)
	}

	// This should trigger compaction.
	if err = c.Add(ctx, "foo3", []byte("bar3"), nil); err != nil {
		t.Error(err)
	}

	exp = "bar"
	if act, err := c.Get(ctx, "foo"); err != nil {
		t.Error(err)
	} else if string(act) != exp {
		t.Errorf("Wrong result: %v != %v", string(act), exp)
	}

	exp = "bar2"
	if act, err := c.Get(ctx, "foo2"); err != nil {
		t.Error(err)
	} else if string(act) != exp {
		t.Errorf("Wrong result: %v != %v", string(act), exp)
	}
}

func TestMemoryCacheCompactionOnRead(t *testing.T) {
	defConf, err := memCacheConfig().ParseYAML(`
default_ttl: 0s
compaction_interval: 1ns
`, nil)
	require.NoError(t, err)

	c, err := newMemCacheFromConfig(defConf)
	require.NoError(t, err)

	ctx := t.Context()

	expErr := service.ErrKeyNotFound
	if _, act := c.Get(ctx, "foo"); act != expErr {
		t.Errorf("Wrong error returned: %v != %v", act, expErr)
	}

	if err = c.Set(ctx, "foo", []byte("1"), nil); err != nil {
		t.Error(err)
	}

	<-time.After(time.Millisecond * 50)

	// This should trigger compaction.
	if _, act := c.Get(ctx, "foo"); act != expErr {
		t.Errorf("Wrong error returned: %v != %v", act, expErr)
	}
}

func TestMemoryCacheAddExpiredKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The compaction interval is far longer than the TTL, so the expired
		// item is still in the map when the key is added again.
		conf, err := memCacheConfig().ParseYAML(`
default_ttl: 1m
compaction_interval: 1h
`, nil)
		require.NoError(t, err)

		c, err := newMemCacheFromConfig(conf)
		require.NoError(t, err)

		ctx := t.Context()

		require.NoError(t, c.Add(ctx, "foo", []byte("1"), nil))
		require.ErrorIs(t, c.Add(ctx, "foo", []byte("2"), nil), service.ErrKeyAlreadyExists)

		time.Sleep(2 * time.Minute)

		_, err = c.Get(ctx, "foo")
		require.ErrorIs(t, err, service.ErrKeyNotFound)

		require.NoError(t, c.Add(ctx, "foo", []byte("3"), nil))

		res, err := c.Get(ctx, "foo")
		require.NoError(t, err)
		assert.Equal(t, "3", string(res))

		// The replacement has a fresh TTL.
		require.ErrorIs(t, c.Add(ctx, "foo", []byte("4"), nil), service.ErrKeyAlreadyExists)

		time.Sleep(2 * time.Minute)

		ttl := time.Hour
		require.NoError(t, c.Add(ctx, "foo", []byte("5"), &ttl))

		time.Sleep(2 * time.Minute)

		require.ErrorIs(t, c.Add(ctx, "foo", []byte("6"), nil), service.ErrKeyAlreadyExists)
	})
}

func TestMemoryCacheAddExpiryDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conf, err := memCacheConfig().ParseYAML(`
default_ttl: 1m
compaction_interval: ""
`, nil)
		require.NoError(t, err)

		c, err := newMemCacheFromConfig(conf)
		require.NoError(t, err)

		ctx := t.Context()

		require.NoError(t, c.Add(ctx, "foo", []byte("1"), nil))

		time.Sleep(2 * time.Minute)

		require.ErrorIs(t, c.Add(ctx, "foo", []byte("2"), nil), service.ErrKeyAlreadyExists)

		res, err := c.Get(ctx, "foo")
		require.NoError(t, err)
		assert.Equal(t, "1", string(res))
	})
}

func TestMemoryCacheAddInitValueNeverExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conf, err := memCacheConfig().ParseYAML(`
default_ttl: 1m
compaction_interval: 1m
init_values:
  foo: bar
`, nil)
		require.NoError(t, err)

		c, err := newMemCacheFromConfig(conf)
		require.NoError(t, err)

		time.Sleep(time.Hour)

		require.ErrorIs(t, c.Add(t.Context(), "foo", []byte("2"), nil), service.ErrKeyAlreadyExists)
	})
}

func TestMemoryCacheRejectedAddCompacts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conf, err := memCacheConfig().ParseYAML(`
default_ttl: 1m
compaction_interval: 5m
`, nil)
		require.NoError(t, err)

		c, err := newMemCacheFromConfig(conf)
		require.NoError(t, err)

		ctx := t.Context()

		longTTL := time.Hour
		require.NoError(t, c.Add(ctx, "live", []byte("1"), &longTTL))
		for i := range 10 {
			require.NoError(t, c.Add(ctx, fmt.Sprintf("old%v", i), []byte("1"), nil))
		}

		time.Sleep(10 * time.Minute)

		// A workload of nothing but duplicates must still clear expired items.
		require.ErrorIs(t, c.Add(ctx, "live", []byte("2"), nil), service.ErrKeyAlreadyExists)

		s := c.getShard("live")
		s.RLock()
		defer s.RUnlock()
		assert.Len(t, s.items, 1)
		assert.Contains(t, s.items, "live")
	})
}

//------------------------------------------------------------------------------

func BenchmarkMemoryShards1(b *testing.B) {
	defConf, err := memCacheConfig().ParseYAML(`
default_ttl: 0s
compaction_interval: ""
`, nil)
	require.NoError(b, err)

	c, err := newMemCacheFromConfig(defConf)
	require.NoError(b, err)

	ctx := b.Context()

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		key, value := fmt.Sprintf("key%v", i), fmt.Appendf(nil, "foo%v", i)

		assert.NoError(b, c.Set(ctx, key, value, nil))

		res, err := c.Get(ctx, key)
		require.NoError(b, err)
		assert.Equal(b, value, res)
	}
}

func BenchmarkMemoryShards10(b *testing.B) {
	defConf, err := memCacheConfig().ParseYAML(`
default_ttl: 0s
compaction_interval: ""
shards: 10
`, nil)
	require.NoError(b, err)

	c, err := newMemCacheFromConfig(defConf)
	require.NoError(b, err)

	ctx := b.Context()

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		key, value := fmt.Sprintf("key%v", i), fmt.Appendf(nil, "foo%v", i)

		assert.NoError(b, c.Set(ctx, key, value, nil))

		res, err := c.Get(ctx, key)
		require.NoError(b, err)
		assert.Equal(b, value, res)
	}
}

func BenchmarkMemoryShards100(b *testing.B) {
	defConf, err := memCacheConfig().ParseYAML(`
default_ttl: 0s
compaction_interval: ""
shards: 10
`, nil)
	require.NoError(b, err)

	c, err := newMemCacheFromConfig(defConf)
	require.NoError(b, err)

	ctx := b.Context()

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		key, value := fmt.Sprintf("key%v", i), fmt.Appendf(nil, "foo%v", i)

		assert.NoError(b, c.Set(ctx, key, value, nil))

		res, err := c.Get(ctx, key)
		require.NoError(b, err)
		assert.Equal(b, value, res)
	}
}

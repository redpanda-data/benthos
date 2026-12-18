// Copyright 2025 Redpanda Data, Inc.

package input_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/component"
	"github.com/redpanda-data/benthos/v4/internal/component/input"
	"github.com/redpanda-data/benthos/v4/internal/component/metrics"
	"github.com/redpanda-data/benthos/v4/internal/manager/mock"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

type mockAsyncReader struct {
	msgsToSnd []message.Batch
	ackRcvd   []error
	ackMut    sync.Mutex

	connChan       chan error
	readChan       chan error
	ackChan        chan error
	closeAsyncChan chan struct{}
	closeAsyncOnce sync.Once

	unblockCloseAsyncChan chan struct{}
	waitForCloseChan      chan error
}

func newMockAsyncReader() *mockAsyncReader {
	unblockCloseAsyncChan := make(chan struct{})
	close(unblockCloseAsyncChan)

	waitForCloseChan := make(chan error, 1)
	waitForCloseChan <- nil

	return &mockAsyncReader{
		connChan:              make(chan error),
		readChan:              make(chan error),
		ackChan:               make(chan error),
		closeAsyncChan:        make(chan struct{}),
		unblockCloseAsyncChan: unblockCloseAsyncChan,
		waitForCloseChan:      waitForCloseChan,
	}
}

func (r *mockAsyncReader) ConnectionTest(ctx context.Context) component.ConnectionTestResults {
	return component.ConnectionTestNotSupported(mock.NewManager()).AsList()
}

func (r *mockAsyncReader) Connect(ctx context.Context) error {
	cerr, open := <-r.connChan
	if !open {
		return component.ErrNotConnected
	}
	return cerr
}

func (r *mockAsyncReader) ReadBatch(ctx context.Context) (message.Batch, input.AsyncAckFn, error) {
	select {
	case <-ctx.Done():
		return nil, nil, component.ErrTimeout
	case err, open := <-r.readChan:
		if !open {
			return nil, nil, component.ErrNotConnected
		}
		if err != nil {
			return nil, nil, err
		}
	}
	r.ackMut.Lock()
	r.ackRcvd = append(r.ackRcvd, errors.New("ack not received"))
	i := len(r.ackRcvd) - 1
	r.ackMut.Unlock()

	nextMsg := message.Batch{message.NewPart(nil)}
	if len(r.msgsToSnd) > 0 {
		nextMsg = r.msgsToSnd[0]
		r.msgsToSnd = r.msgsToSnd[1:]
	}

	return nextMsg.DeepCopy(), func(ctx context.Context, res error) error {
		r.ackMut.Lock()
		r.ackRcvd[i] = res
		r.ackMut.Unlock()
		select {
		case err := <-r.ackChan:
			return err
		case <-ctx.Done():
		}
		return nil
	}, nil
}

func (r *mockAsyncReader) Close(ctx context.Context) error {
	<-r.unblockCloseAsyncChan
	r.closeAsyncOnce.Do(func() {
		close(r.closeAsyncChan)
	})
	return <-r.waitForCloseChan
}

//------------------------------------------------------------------------------

type asyncReaderCantConnect struct{}

func (r asyncReaderCantConnect) ConnectionTest(ctx context.Context) component.ConnectionTestResults {
	return component.ConnectionTestNotSupported(mock.NewManager()).AsList()
}

func (r asyncReaderCantConnect) Connect(ctx context.Context) error {
	return component.ErrNotConnected
}

func (r asyncReaderCantConnect) ReadBatch(ctx context.Context) (message.Batch, input.AsyncAckFn, error) {
	return nil, nil, component.ErrNotConnected
}
func (r asyncReaderCantConnect) Close(ctx context.Context) error { return nil }

func TestAsyncReaderCantConnect(t *testing.T) {
	r, err := input.NewAsyncReader("foo", asyncReaderCantConnect{}, mock.NewManager())
	require.NoError(t, err)

	r.TriggerStartConsuming()

	// We will fail to connect but should still exit immediately.
	r.TriggerStopConsuming()
	require.NoError(t, r.WaitForClose(t.Context()))
}

//------------------------------------------------------------------------------

type asyncReaderCantRead struct {
	connected int
}

func (r *asyncReaderCantRead) ConnectionTest(ctx context.Context) component.ConnectionTestResults {
	return component.ConnectionTestNotSupported(mock.NewManager()).AsList()
}

func (r *asyncReaderCantRead) Connect(ctx context.Context) error {
	r.connected++
	return errors.New("nope")
}

func (r *asyncReaderCantRead) ReadBatch(ctx context.Context) (message.Batch, input.AsyncAckFn, error) {
	return nil, nil, component.ErrNotConnected
}
func (r *asyncReaderCantRead) Close(ctx context.Context) error { return nil }

func TestAsyncReaderCantRead(t *testing.T) {
	readerImpl := &asyncReaderCantRead{}

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	require.NoError(t, err)

	r.TriggerStartConsuming()

	ctx, done := context.WithTimeout(t.Context(), time.Second*30)
	defer done()

	r.TriggerStopConsuming()
	require.NoError(t, r.WaitForClose(ctx))

	assert.Less(t, readerImpl.connected, 2)
}

//------------------------------------------------------------------------------

func TestAsyncReaderTypeClosedOnConn(t *testing.T) {
	readerImpl := newMockAsyncReader()

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Error(err)
		return
	}

	r.TriggerStartConsuming()

	go func() {
		select {
		case readerImpl.connChan <- component.ErrTypeClosed:
		case <-time.After(time.Second):
		}
	}()

	ctx, done := context.WithTimeout(t.Context(), time.Second*30)
	defer done()

	require.NoError(t, r.WaitForClose(ctx))
}

func TestAsyncReaderTypeClosedOnReconn(t *testing.T) {
	readerImpl := newMockAsyncReader()

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Error(err)
		return
	}

	r.TriggerStartConsuming()

	go func() {
		select {
		case readerImpl.connChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.readChan <- component.ErrNotConnected:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.connChan <- component.ErrTypeClosed:
		case <-time.After(time.Second):
		}
	}()

	ctx, done := context.WithTimeout(t.Context(), time.Second*30)
	defer done()

	require.NoError(t, r.WaitForClose(ctx))
}

func TestAsyncReaderTypeClosedOnReread(t *testing.T) {
	readerImpl := newMockAsyncReader()

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Fatal(err)
	}

	r.TriggerStartConsuming()

	go func() {
		select {
		case readerImpl.connChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.readChan <- component.ErrNotConnected:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.connChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.readChan <- component.ErrTypeClosed:
		case <-time.After(time.Second):
		}
	}()

	ctx, done := context.WithTimeout(t.Context(), time.Second*30)
	defer done()

	require.NoError(t, r.WaitForClose(ctx))
}

//------------------------------------------------------------------------------

func TestAsyncReaderCanReconnect(t *testing.T) {
	tCtx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()

	readerImpl := newMockAsyncReader()

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Error(err)
		return
	}

	go func() {
		select {
		case readerImpl.connChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.readChan <- component.ErrNotConnected:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.connChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.readChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.ackChan <- nil:
		case <-time.After(time.Second):
		}
	}()

	r.TriggerStartConsuming()

	var ts message.Transaction
	var open bool
	select {
	case ts, open = <-r.TransactionChan():
		if !open {
			t.Fatal("Closed early")
		}
	case <-time.After(time.Second):
		t.Error("Timed out")
	}
	require.NoError(t, ts.Ack(tCtx, nil))

	// We will be failing to send but should still exit immediately.
	r.TriggerStopConsuming()

	go func() {
		select {
		case readerImpl.readChan <- nil:
		case readerImpl.connChan <- component.ErrNotConnected:
		case <-time.After(time.Second):
		}
	}()

	require.NoError(t, r.WaitForClose(tCtx))
}

func TestAsyncReaderFailsReconnect(t *testing.T) {
	tCtx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()

	readerImpl := newMockAsyncReader()

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Error(err)
		return
	}

	go func() {
		select {
		case readerImpl.connChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.readChan <- component.ErrNotConnected:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.connChan <- component.ErrNotConnected:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.connChan <- nil:
		case <-time.After(time.Second * 2):
		}
		select {
		case readerImpl.readChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.ackChan <- nil:
		case <-time.After(time.Second):
		}
	}()

	r.TriggerStartConsuming()

	var ts message.Transaction
	var open bool
	select {
	case ts, open = <-r.TransactionChan():
		if !open {
			t.Fatal("Closed early")
		}
	case <-time.After(time.Second * 2):
		t.Error("Timed out")
	}
	require.NoError(t, ts.Ack(tCtx, nil))

	// We will be failing to send but should still exit immediately.
	r.TriggerStopConsuming()

	go func() {
		select {
		case readerImpl.readChan <- nil:
		case <-time.After(time.Second):
		}
	}()

	require.NoError(t, r.WaitForClose(tCtx))
}

func TestAsyncReaderCloseDuringReconnect(t *testing.T) {
	readerImpl := newMockAsyncReader()

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Fatal(err)
	}

	r.TriggerStartConsuming()

	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}
	select {
	case readerImpl.readChan <- component.ErrNotConnected:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}

	go func() {
		select {
		case readerImpl.connChan <- component.ErrNotConnected:
		case <-time.After(time.Second):
		}
		close(readerImpl.connChan)
	}()

	// We will be failing to send but should still exit immediately.
	r.TriggerStopConsuming()
	close(readerImpl.readChan)

	ctx, done := context.WithTimeout(t.Context(), time.Second*30)
	defer done()

	require.NoError(t, r.WaitForClose(ctx))
}

func TestAsyncReaderHappyPath(t *testing.T) {
	tCtx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()

	exp := [][]byte{[]byte("foo"), []byte("bar")}

	readerImpl := newMockAsyncReader()
	readerImpl.msgsToSnd = []message.Batch{message.QuickBatch(exp)}

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Fatal(err)
	}

	r.TriggerStartConsuming()

	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}

	go func() {
		select {
		case readerImpl.readChan <- nil:
		case <-time.After(time.Second):
		}
		select {
		case readerImpl.ackChan <- nil:
		case <-time.After(time.Second):
		}
	}()

	var ts message.Transaction
	var open bool

	select {
	case ts, open = <-r.TransactionChan():
		if !open {
			t.Fatal("Chan closed")
		}
		if act := message.GetAllBytes(ts.Payload); !reflect.DeepEqual(exp, act) {
			t.Errorf("Wrong message returned: %v != %v", act, exp)
		}
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}
	require.NoError(t, ts.Ack(tCtx, nil))

	// We will be failing to send but should still exit immediately.
	r.TriggerStopConsuming()
	close(readerImpl.readChan)
	close(readerImpl.connChan)

	require.NoError(t, r.WaitForClose(tCtx))

	if readerImpl.ackRcvd[0] != nil {
		t.Error(readerImpl.ackRcvd[0])
	}
}

func TestAsyncReaderCloseWithPendingAcks(t *testing.T) {
	tCtx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()

	exp := [][]byte{[]byte("hello world")}

	readerImpl := newMockAsyncReader()
	readerImpl.msgsToSnd = []message.Batch{message.QuickBatch(exp)}

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	require.NoError(t, err)

	r.TriggerStartConsuming()

	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}

	go func() {
		select {
		case readerImpl.readChan <- nil:
		case <-time.After(time.Second):
		}
	}()

	var ts message.Transaction
	var open bool

	select {
	case ts, open = <-r.TransactionChan():
		require.True(t, open)
		assert.Equal(t, exp, message.GetAllBytes(ts.Payload))
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}
	require.NoError(t, ts.Ack(tCtx, nil))

	// Blocking the reader ack for now
	r.TriggerStopConsuming()

	select {
	case <-readerImpl.closeAsyncChan:
		t.Fatal("reader closed early")
	// case <-time.After(time.Millisecond * 100):
	case <-time.After(time.Second):
	}

	select {
	case readerImpl.ackChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}

	select {
	case <-readerImpl.closeAsyncChan:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}

	if readerImpl.ackRcvd[0] != nil {
		t.Error(readerImpl.ackRcvd[0])
	}
}

func TestAsyncReaderSadPath(t *testing.T) {
	tCtx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()

	exp := [][]byte{[]byte("foo"), []byte("bar")}
	expErr := errors.New("test error")

	readerImpl := newMockAsyncReader()
	readerImpl.msgsToSnd = []message.Batch{message.QuickBatch(exp)}

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Fatal(err)
	}

	r.TriggerStartConsuming()

	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}

	go func() {
		for {
			select {
			case readerImpl.readChan <- nil:
				select {
				case readerImpl.ackChan <- nil:
				case <-time.After(time.Second):
				}
				return
			case readerImpl.connChan <- nil:
			case <-time.After(time.Second):
			}
		}
	}()

	var ts message.Transaction
	var open bool

	select {
	case ts, open = <-r.TransactionChan():
		if !open {
			t.Fatal("Chan closed")
		}
		if act := message.GetAllBytes(ts.Payload); !reflect.DeepEqual(exp, act) {
			t.Errorf("Wrong message returned: %v != %v", act, exp)
		}
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}
	require.NoError(t, ts.Ack(tCtx, expErr))

	// We will be failing to send but should still exit immediately.
	r.TriggerStopConsuming()
	close(readerImpl.readChan)
	close(readerImpl.connChan)

	require.NoError(t, r.WaitForClose(tCtx))

	if actErr := readerImpl.ackRcvd[0]; expErr != actErr {
		t.Errorf("Wrong response received: %v != %v", actErr, expErr)
	}
}

func TestAsyncReaderParallel(t *testing.T) {
	tCtx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()

	expMsgs := []string{}
	for i := range 10 {
		expMsgs = append(expMsgs, fmt.Sprintf("message: %v", i))
	}
	readerImpl := newMockAsyncReader()
	for _, str := range expMsgs {
		readerImpl.msgsToSnd = append(readerImpl.msgsToSnd, message.QuickBatch([][]byte{[]byte(str)}))
	}

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	if err != nil {
		t.Fatal(err)
	}

	r.TriggerStartConsuming()

	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}

	go func() {
		for range expMsgs {
			select {
			case readerImpl.readChan <- nil:
			case <-time.After(time.Second):
			}
		}
	}()

	expErrs := []error{}
	for i := range expMsgs {
		expErrs = append(expErrs, fmt.Errorf("err %v", i))
	}

	resFns := make([]func(context.Context, error) error, len(expMsgs))
	for i, mStr := range expMsgs {
		var ts message.Transaction
		var open bool
		select {
		case ts, open = <-r.TransactionChan():
			if !open {
				t.Fatal("Chan closed")
			}
			if act, exp := string(ts.Payload.Get(0).AsBytes()), mStr; exp != act {
				t.Errorf("Wrong message returned: %v != %v", act, exp)
			}
			resFns[i] = ts.Ack
		case <-time.After(time.Second):
			t.Fatal("Timed out")
		}
	}

	go func() {
		for range expErrs {
			select {
			case readerImpl.ackChan <- nil:
			case <-time.After(time.Second):
			}
		}
	}()

	for i, e := range expErrs {
		require.NoError(t, resFns[i](tCtx, e))
	}

	// We will be failing to send but should still exit immediately.
	r.TriggerStopConsuming()
	close(readerImpl.readChan)
	close(readerImpl.connChan)

	require.NoError(t, r.WaitForClose(tCtx))

	if exp, act := expErrs, readerImpl.ackRcvd; !reflect.DeepEqual(exp, act) {
		t.Errorf("Unexpected errors returned: %v != %v", act, exp)
	}
}

type asyncReaderCantReadOrConnect struct {
	connected int
}

func (r *asyncReaderCantReadOrConnect) ConnectionTest(ctx context.Context) component.ConnectionTestResults {
	return component.ConnectionTestNotSupported(mock.NewManager()).AsList()
}

func (r *asyncReaderCantReadOrConnect) Connect(ctx context.Context) error {
	r.connected++
	return errors.New("sorry")
}

func (r *asyncReaderCantReadOrConnect) ReadBatch(ctx context.Context) (message.Batch, input.AsyncAckFn, error) {
	return nil, nil, component.ErrNotConnected
}
func (r *asyncReaderCantReadOrConnect) Close(ctx context.Context) error { return nil }

func TestAsyncReaderTypeConnMaxExceeded(t *testing.T) {
	readerImpl := &asyncReaderCantReadOrConnect{}

	boff := backoff.NewExponentialBackOff()
	boff.InitialInterval = time.Millisecond
	boff.MaxInterval = time.Millisecond * 10

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager(), input.AsyncReaderWithConnBackOff(backoff.WithMaxRetries(boff, 3)))
	require.NoError(t, err)

	r.TriggerStartConsuming()

	ctx, done := context.WithTimeout(t.Context(), time.Second*30)
	defer done()

	require.NoError(t, r.WaitForClose(ctx))
	assert.Equal(t, 4, readerImpl.connected)
}

// asyncReaderConnLoses accepts every Connect() call but always fails to read,
// forcing the reconnect loop to run repeatedly. It closes connsAtTarget once
// the target number of connects is reached.
type asyncReaderConnLoses struct {
	connects      atomic.Int32
	target        int32
	connsAtTarget chan struct{}
}

func newAsyncReaderConnLoses(target int32) *asyncReaderConnLoses {
	return &asyncReaderConnLoses{target: target, connsAtTarget: make(chan struct{})}
}

func (r *asyncReaderConnLoses) ConnectionTest(context.Context) component.ConnectionTestResults {
	return component.ConnectionTestNotSupported(mock.NewManager()).AsList()
}

func (r *asyncReaderConnLoses) Connect(context.Context) error {
	if r.connects.Add(1) == r.target {
		close(r.connsAtTarget)
	}
	return nil
}

func (r *asyncReaderConnLoses) ReadBatch(context.Context) (message.Batch, input.AsyncAckFn, error) {
	return nil, nil, component.ErrNotConnected
}
func (r *asyncReaderConnLoses) Close(context.Context) error { return nil }

// TestAsyncReaderConnLostBacksOff verifies that backoff throttles reconnects
// when a connection succeeds but immediately drops.
//
// It waits until the loop has reconnected a fixed number of times, then asserts
// that reaching that count took at least the reconnect floor between them.
func TestAsyncReaderConnLostBacksOff(t *testing.T) {
	const (
		targetConnect  = int32(3)
		reconnectFloor = 100 * time.Millisecond
	)
	readerImpl := newAsyncReaderConnLoses(targetConnect)
	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	require.NoError(t, err)

	start := time.Now()
	r.TriggerStartConsuming()

	select {
	case <-readerImpl.connsAtTarget:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %d connects, only saw %d", targetConnect, readerImpl.connects.Load())
	}
	elapsed := time.Since(start)

	r.TriggerStopConsuming()
	require.NoError(t, r.WaitForClose(t.Context()))

	// multiply by 0.9 to give some leeway for repeatability
	expectedDuration := time.Duration(targetConnect-1) * time.Duration(float64(reconnectFloor)*0.9)
	assert.GreaterOrEqual(t, elapsed, expectedDuration, "reconnect loop was not throttled after lost connections")
}

// TestAsyncReaderConnLostRedialsWhenMaxRetriesZero verifies that losing a
// connection does not spend the connect-retry budget. connection.max_retries
// governs failed Connect() calls, not lost connections, so with max_retries set
// to 0 the input must still redial after a drop and only give up if that redial
// fails. It must not terminate on the drop alone.
func TestAsyncReaderConnLostRedialsWhenMaxRetriesZero(t *testing.T) {
	const (
		maxRetries     = 0
		targetConnects = int32(2)
	)

	readerImpl := newAsyncReaderConnLoses(targetConnects)
	connBoff := backoff.WithMaxRetries(backoff.NewConstantBackOff(5*time.Millisecond), maxRetries)

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager(), input.AsyncReaderWithConnBackOff(connBoff))
	require.NoError(t, err)

	r.TriggerStartConsuming()

	select {
	case <-readerImpl.connsAtTarget:
		assert.Equal(t, targetConnects, readerImpl.connects.Load())
	case <-time.After(2 * time.Second):
		t.Fatalf("expected %d connects after drop, but got %d", targetConnects, readerImpl.connects.Load())
	}

	r.TriggerStopConsuming()
	require.NoError(t, r.WaitForClose(t.Context()))
}

//------------------------------------------------------------------------------

func TestAsyncReaderConnectionMetricsHaveComponentLabel(t *testing.T) {
	tCtx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()

	localMetrics := metrics.NewLocal()
	mgr := mock.NewManager()
	mgr.M = metrics.NewNamespaced(localMetrics).WithLabels("label", "", "path", "root.input")

	readerImpl := newMockAsyncReader()
	r, err := input.NewAsyncReader("my_kafka_input", readerImpl, mgr)
	require.NoError(t, err)

	r.TriggerStartConsuming()

	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out waiting for connection")
	}

	r.TriggerStopConsuming()
	close(readerImpl.readChan)
	close(readerImpl.connChan)
	require.NoError(t, r.WaitForClose(tCtx))

	counters := localMetrics.GetCounters()
	assert.Equal(t, int64(1), counters[`input_connection_up{component="my_kafka_input",label="",path="root.input"}`])
}

func TestAsyncReaderFailedConnectionMetricsHaveComponentLabel(t *testing.T) {
	localMetrics := metrics.NewLocal()
	mgr := mock.NewManager()
	mgr.M = metrics.NewNamespaced(localMetrics).WithLabels("label", "", "path", "root.input")

	readerImpl := newMockAsyncReader()
	r, err := input.NewAsyncReader("my_kafka_input", readerImpl, mgr)
	require.NoError(t, err)

	r.TriggerStartConsuming()

	// Send a failed connection then a successful one
	select {
	case readerImpl.connChan <- errors.New("connection refused"):
	case <-time.After(time.Second):
		t.Fatal("Timed out")
	}
	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second * 2):
		t.Fatal("Timed out waiting for reconnect")
	}

	r.TriggerStopConsuming()
	close(readerImpl.readChan)

	ctx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()
	require.NoError(t, r.WaitForClose(ctx))

	counters := localMetrics.GetCounters()
	assert.Equal(t, int64(1), counters[`input_connection_failed{component="my_kafka_input",label="",path="root.input"}`])
}

func TestAsyncReaderLostConnectionMetricsHaveComponentLabel(t *testing.T) {
	localMetrics := metrics.NewLocal()
	mgr := mock.NewManager()
	mgr.M = metrics.NewNamespaced(localMetrics).WithLabels("label", "", "path", "root.input")

	readerImpl := newMockAsyncReader()
	r, err := input.NewAsyncReader("my_kafka_input", readerImpl, mgr)
	require.NoError(t, err)

	r.TriggerStartConsuming()

	// Connect successfully, then signal a lost connection, then reconnect
	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second):
		t.Fatal("Timed out waiting for connection")
	}
	select {
	case readerImpl.readChan <- component.ErrNotConnected:
	case <-time.After(time.Second):
		t.Fatal("Timed out triggering lost connection")
	}
	select {
	case readerImpl.connChan <- nil:
	case <-time.After(time.Second * 2):
		t.Fatal("Timed out waiting for reconnect")
	}

	r.TriggerStopConsuming()
	close(readerImpl.readChan)

	ctx, done := context.WithTimeout(t.Context(), time.Second*5)
	defer done()
	require.NoError(t, r.WaitForClose(ctx))

	counters := localMetrics.GetCounters()
	assert.GreaterOrEqual(t, counters[`input_connection_lost{component="my_kafka_input",label="",path="root.input"}`], int64(1))
}

func BenchmarkAsyncReaderGenerateN1(b *testing.B) {
	benchmarkAsyncReaderGenerateN(b, 1)
}

func BenchmarkAsyncReaderGenerateN10(b *testing.B) {
	benchmarkAsyncReaderGenerateN(b, 10)
}

func BenchmarkAsyncReaderGenerateN100(b *testing.B) {
	benchmarkAsyncReaderGenerateN(b, 100)
}

func BenchmarkAsyncReaderGenerateN1000(b *testing.B) {
	benchmarkAsyncReaderGenerateN(b, 1000)
}

type mockStaticReader struct {
	d []byte
}

func (r *mockStaticReader) ConnectionTest(ctx context.Context) component.ConnectionTestResults {
	return component.ConnectionTestNotSupported(mock.NewManager()).AsList()
}

func (r *mockStaticReader) Connect(ctx context.Context) error {
	return nil
}

func (r *mockStaticReader) ReadBatch(ctx context.Context) (message.Batch, input.AsyncAckFn, error) {
	nextMsg := message.QuickBatch([][]byte{r.d})
	return nextMsg, func(ctx context.Context, res error) error {
		return nil
	}, nil
}

func (r *mockStaticReader) Close(ctx context.Context) error {
	return nil
}

func benchmarkAsyncReaderGenerateN(b *testing.B, capacity int) {
	tCtx, done := context.WithTimeout(b.Context(), time.Second*5)
	defer done()

	readerImpl := &mockStaticReader{
		d: []byte(`root = "hello world"`),
	}

	r, err := input.NewAsyncReader("foo", readerImpl, mock.NewManager())
	require.NoError(b, err)

	b.Cleanup(func() {
		ctx, done := context.WithTimeout(b.Context(), time.Second*30)
		defer done()

		r.TriggerStopConsuming()
		require.NoError(b, r.WaitForClose(ctx))
	})

	r.TriggerStartConsuming()

	resFns := make([]func(context.Context, error) error, capacity)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N/capacity; i++ {
		for j := range capacity {
			select {
			case ts, open := <-r.TransactionChan():
				require.True(b, open)
				resFns[j] = ts.Ack
			case <-time.After(time.Second):
				b.Fatal("Timed out")
			}
		}

		for j := range capacity {
			require.NoError(b, resFns[j](tCtx, nil))
		}
	}
}

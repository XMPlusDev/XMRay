package limiter

import (
	"errors"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
)

type fakeReader struct {
	mb  buf.MultiBuffer
	err error
}

func (f *fakeReader) ReadMultiBuffer() (buf.MultiBuffer, error) { return f.mb, f.err }
func (f *fakeReader) ReadMultiBufferTimeout(time.Duration) (buf.MultiBuffer, error) {
	return f.mb, f.err
}

type fakeWriter struct{ bytes int32 }

func (f *fakeWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	f.bytes += mb.Len()
	buf.ReleaseMulti(mb)
	return nil
}

func data(s string) buf.MultiBuffer { return buf.MergeBytes(nil, []byte(s)) }

// Traffic is noted when bytes move, in either direction, and not for empty reads and writes.
func TestActivityWrappersNoteTraffic(t *testing.T) {
	l := &Limiter{}
	touches := 0
	touch := func() error { touches++; return nil }

	r := l.ActivityReader(&fakeReader{mb: data("hello")}, touch)
	if mb, err := r.ReadMultiBuffer(); err != nil || mb.Len() != 5 {
		t.Fatalf("read passed on %d bytes, err %v", mb.Len(), err)
	}
	empty := l.ActivityReader(&fakeReader{}, touch)
	empty.ReadMultiBuffer()

	tr := l.ActivityTimeoutReader(&fakeReader{mb: data("hi")}, touch)
	if _, err := tr.ReadMultiBufferTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.ReadMultiBuffer(); err != nil {
		t.Fatal(err)
	}

	inner := &fakeWriter{}
	w := l.ActivityWriter(inner, touch)
	if err := w.WriteMultiBuffer(data("world")); err != nil || inner.bytes != 5 {
		t.Fatalf("write passed on %d bytes, err %v", inner.bytes, err)
	}
	w.WriteMultiBuffer(nil)

	if touches != 4 {
		t.Errorf("%d touches, want 4 (a read, two timeout reads and a write)", touches)
	}
}

// An address that was turned away ends the link: nothing is read through or written on.
func TestActivityWrappersStopATurnedAwayAddress(t *testing.T) {
	l := &Limiter{}
	away := func() error { return errTurnedAway }

	if mb, err := l.ActivityReader(&fakeReader{mb: data("x")}, away).ReadMultiBuffer(); !errors.Is(err, errTurnedAway) || mb.Len() != 0 {
		t.Errorf("reader: %d bytes, err %v", mb.Len(), err)
	}
	if _, err := l.ActivityTimeoutReader(&fakeReader{mb: data("x")}, away).ReadMultiBufferTimeout(time.Second); !errors.Is(err, errTurnedAway) {
		t.Errorf("timeout reader: %v", err)
	}
	inner := &fakeWriter{}
	if err := l.ActivityWriter(inner, away).WriteMultiBuffer(data("x")); !errors.Is(err, errTurnedAway) || inner.bytes != 0 {
		t.Errorf("writer: %d bytes written, err %v", inner.bytes, err)
	}
}

// A reader that can read with a timeout still can once wrapped, as the dispatcher relies on it.
func TestActivityTimeoutReaderKeepsTheTimeoutRead(t *testing.T) {
	var r buf.Reader = (&Limiter{}).ActivityTimeoutReader(&fakeReader{}, func() error { return nil })
	if _, ok := r.(buf.TimeoutReader); !ok {
		t.Error("the wrapped reader lost ReadMultiBufferTimeout")
	}
}

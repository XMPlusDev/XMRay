package limiter

import (
	"context"
	"io"
	"testing"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/transport/pipe"
	"golang.org/x/time/rate"
)

// What mux does to an XUDP session's reader when it closes it, on a speed limited one.
func TestRatePipeSurvivesXUDPClose(t *testing.T) {
	source, sourceWriter := pipe.New()
	ctx, cancel := context.WithCancel(context.Background())
	var reader buf.Reader = (&Limiter{}).RatePipe(ctx, source, rate.NewLimiter(rate.Inf, 1024))
	cancel() // the connection that opened the session is gone; the session is not

	send := func(s string) {
		if err := sourceWriter.WriteMultiBuffer(buf.MultiBuffer{buf.FromBytes([]byte(s))}); err != nil {
			t.Fatalf("write %q: %v", s, err)
		}
	}
	receive := func() (string, error) {
		mb, err := reader.ReadMultiBuffer()
		defer buf.ReleaseMulti(mb)
		return mb.String(), err
	}

	send("one")
	if got, err := receive(); got != "one" {
		t.Fatalf("got %q, %v", got, err)
	}
	// the assertion that panicked
	p := reader.(*pipe.Reader)
	p.ReturnAnError(io.EOF)
	if _, err := receive(); err == nil {
		t.Fatal("the injected error was not returned")
	}
	p.Recover()
	send("two")
	if got, err := receive(); got != "two" {
		t.Fatalf("after recovering got %q, %v", got, err)
	}
	// closing the session stops the source too
	p.Interrupt()
	_ = sourceWriter.WriteMultiBuffer(buf.MultiBuffer{buf.FromBytes([]byte("late"))})
	for i := 0; ; i++ {
		if err := sourceWriter.WriteMultiBuffer(buf.MultiBuffer{buf.FromBytes([]byte("x"))}); err != nil {
			break
		}
		if i == 10000 {
			t.Fatal("the source was never interrupted")
		}
	}
}

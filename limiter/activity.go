package limiter

import (
	"time"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
)

// The wrappers below tell the presence tracker that bytes are moving on a link, so an address
// whose connections have gone silent (a phone that left for another network) stops counting.
// touch is the function Watch returned. An error from it, an address that lost its place while
// idle, ends the link like any read or write error.

// ActivityWriter notes every write that carries data.
func (l *Limiter) ActivityWriter(writer buf.Writer, touch func() error) buf.Writer {
	return &activityWriter{Writer: writer, touch: touch}
}

// ActivityReader notes every read that returns data.
func (l *Limiter) ActivityReader(reader buf.Reader, touch func() error) buf.Reader {
	return &activityReader{Reader: reader, touch: touch}
}

// ActivityTimeoutReader is ActivityReader for a reader that also reads with a timeout.
func (l *Limiter) ActivityTimeoutReader(reader buf.TimeoutReader, touch func() error) buf.TimeoutReader {
	return &activityTimeoutReader{Reader: reader, touch: touch}
}

type activityWriter struct {
	Writer buf.Writer
	touch  func() error
}

func (w *activityWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	if mb.Len() > 0 {
		if err := w.touch(); err != nil {
			buf.ReleaseMulti(mb)
			return err
		}
	}
	return w.Writer.WriteMultiBuffer(mb)
}

func (w *activityWriter) Close() error { return common.Close(w.Writer) }

func (w *activityWriter) Interrupt() { common.Interrupt(w.Writer) }

type activityReader struct {
	Reader buf.Reader
	touch  func() error
}

func (r *activityReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	mb, err := r.Reader.ReadMultiBuffer()
	if mb.Len() > 0 {
		if terr := r.touch(); terr != nil {
			buf.ReleaseMulti(mb)
			return nil, terr
		}
	}
	return mb, err
}

func (r *activityReader) Interrupt() { common.Interrupt(r.Reader) }

type activityTimeoutReader struct {
	Reader buf.TimeoutReader
	touch  func() error
}

func (r *activityTimeoutReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	mb, err := r.Reader.ReadMultiBuffer()
	if mb.Len() > 0 {
		if terr := r.touch(); terr != nil {
			buf.ReleaseMulti(mb)
			return nil, terr
		}
	}
	return mb, err
}

func (r *activityTimeoutReader) ReadMultiBufferTimeout(timeout time.Duration) (buf.MultiBuffer, error) {
	mb, err := r.Reader.ReadMultiBufferTimeout(timeout)
	if mb.Len() > 0 {
		if terr := r.touch(); terr != nil {
			buf.ReleaseMulti(mb)
			return nil, terr
		}
	}
	return mb, err
}

func (r *activityTimeoutReader) Interrupt() { common.Interrupt(r.Reader) }

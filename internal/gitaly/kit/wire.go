package kit

import (
	"io"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	"github.com/banyan-vcs/banyan/internal/gitalypb"
)

func isAllDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(s) > 0
}

func StreamBytes(data []byte, send func([]byte) error) error {
	for off := 0; off < len(data); off += wireChunk {
		end := off + wireChunk
		if end > len(data) {
			end = len(data)
		}
		if err := send(data[off:end]); err != nil {
			return err
		}
	}
	return nil
}

const wireChunk = 1 << 16 // 64KiB wire chunks: a few messages per pack page

// streamWriter adapts a send callback into an io.Writer.
func StreamWriter(send func([]byte) error) io.Writer { return &funcWriter{send: send} }

type funcWriter struct{ send func([]byte) error }

func (f *funcWriter) Write(p []byte) (int, error) {
	if err := f.send(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func PaginationWindow(p *gitalypb.PaginationParameter) (limit, offset uint32) {
	if p == nil {
		return 0, 0
	}
	if l := p.GetLimit(); l > 0 {
		limit = uint32(l)
	}
	if tok := p.GetPageToken(); isAllDigits(tok) {
		n, _ := strconv.ParseUint(tok, 10, 32)
		offset = uint32(n)
	}
	return limit, offset
}

// withDetail attaches protobuf error details to a status error.
func WithDetail(code codes.Code, msg string, details ...protoadapt.MessageV1) error {
	st := status.New(code, msg)
	st, err := st.WithDetails(details...)
	if err != nil {
		return status.Error(code, msg)
	}
	return st.Err()
}

func Itoa(n uint32) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

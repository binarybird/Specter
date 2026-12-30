package provider

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"iter"
)

const maxEvent = 32 << 20 // bytes

// events reads the data of server-sent events. The last one may lack its blank line.
func events(r io.Reader) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		in := bufio.NewReaderSize(r, 64<<10)
		var data []byte
		has := false
		for {
			line, err := readLine(in, maxEvent-len(data))
			if err != nil && err != io.EOF {
				yield(nil, err)
				return
			}
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				if has {
					data = append(data, '\n')
				}
				data, has = append(data, bytes.TrimPrefix(value, []byte(" "))...), true
			}
			if has && (len(line) == 0 || err == io.EOF) {
				if !yield(data, nil) {
					return
				}
				data, has = nil, false
			}
			if err == io.EOF {
				return
			}
		}
	}
}

// readLine returns a line without its end, and io.EOF with the last one.
func readLine(in *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		part, err := in.ReadSlice('\n')
		if len(line)+len(part) > limit {
			return nil, errors.New("the provider sent an event that is too large")
		}
		line = append(line, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r")), err
	}
}

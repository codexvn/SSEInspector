package transport_test

import (
	"bytes"
	"io"
	"testing"

	"sseinspector/client/src/transport"
)

func TestRoundTrip(t *testing.T) {
	for _, encoding := range []transport.Encoding{transport.Identity, transport.Zstd} {
		t.Run(string(encoding), func(t *testing.T) {
			var wire bytes.Buffer
			writer, err := transport.NewEncoder(&wire, encoding)
			if err != nil {
				t.Fatal(err)
			}
			input := bytes.Repeat([]byte("request-and-response"), 50000)
			for offset := 0; offset < len(input); {
				end := min(offset+1023, len(input))
				if _, err = writer.Write(input[offset:end]); err != nil {
					t.Fatal(err)
				}
				offset = end
			}
			if err = writer.Flush(); err != nil {
				t.Fatal(err)
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			reader, err := transport.NewDecoder(&wire, encoding)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			actual, err := io.ReadAll(reader)
			if err != nil || !bytes.Equal(actual, input) {
				t.Fatalf("解码结果不一致: %v", err)
			}
		})
	}
}

func TestUnsupportedEncodingAndCorruption(t *testing.T) {
	if _, err := transport.NewEncoder(io.Discard, "unknown"); err == nil {
		t.Fatal("未知编码应被拒绝")
	}
	if _, err := transport.NewDecoder(bytes.NewReader(nil), "unknown"); err == nil {
		t.Fatal("未知编码应被拒绝")
	}
	reader, err := transport.NewDecoder(bytes.NewReader([]byte("invalid-zstd")), transport.Zstd)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err = io.ReadAll(reader); err == nil {
		t.Fatal("损坏的压缩数据应被拒绝")
	}
}

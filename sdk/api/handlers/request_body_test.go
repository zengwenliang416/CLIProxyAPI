package handlers

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestDefaultMaxDecodedRequestBodyBytesIs80MiB(t *testing.T) {
	if DefaultMaxDecodedRequestBodyBytes != 80<<20 {
		t.Fatalf("DefaultMaxDecodedRequestBodyBytes = %d, want %d", DefaultMaxDecodedRequestBodyBytes, 80<<20)
	}
}

func TestReadRequestBodyWithLimitRejectsEncodedBody(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("x"), 9)))

	_, err := ReadRequestBodyWithLimit(ctx, 8)
	if !IsRequestBodyTooLarge(err) {
		t.Fatalf("ReadRequestBodyWithLimit() error = %v, want request body too large", err)
	}
}

func TestReadRequestBodyWithLimitRejectsDecodedZstdBody(t *testing.T) {
	encoder, errEncoder := zstd.NewWriter(nil)
	if errEncoder != nil {
		t.Fatalf("create zstd encoder: %v", errEncoder)
	}
	defer encoder.Close()

	encoded := encoder.EncodeAll(bytes.Repeat([]byte("x"), 4096), nil)
	if len(encoded) >= 1024 {
		t.Fatalf("compressed fixture = %d bytes, want below limit", len(encoded))
	}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(encoded))
	ctx.Request.Header.Set("Content-Encoding", "zstd")

	_, errRead := ReadRequestBodyWithLimit(ctx, 1024)
	if !IsRequestBodyTooLarge(errRead) {
		t.Fatalf("ReadRequestBodyWithLimit() error = %v, want decoded request body too large", errRead)
	}
}

func TestBaseAPIHandlerReadRequestBodyUsesConfiguredLimit(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte("12345")))
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{MaxDecodedRequestBodyBytes: 4}, nil)

	_, err := handler.ReadRequestBody(ctx)
	if !IsRequestBodyTooLarge(err) {
		t.Fatalf("ReadRequestBody() error = %v, want configured request body limit", err)
	}

	WriteRequestBodyError(ctx, err)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("response status = %d, want %d", recorder.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestParseRequestFormRejectsOversizedBody(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader("prompt=123456789"))
	ctx.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{MaxDecodedRequestBodyBytes: 8}, nil)

	err := handler.ParseRequestForm(ctx)
	if !IsRequestBodyTooLarge(err) {
		t.Fatalf("ParseRequestForm() error = %v, want request body too large", err)
	}
}

func TestParseRequestFormHoldsAdmissionUntilRelease(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader("a=12"))
	ctx.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		MaxDecodedRequestBodyBytes:    64,
		LargeRequestThresholdBytes:    1,
		MaxWaitingLargeRequests:       1,
		MaxInflightRequestMemoryBytes: 64,
	}, nil)

	if err := handler.ParseRequestForm(ctx); err != nil {
		t.Fatalf("ParseRequestForm() error = %v", err)
	}
	handler.requestAdmission.mu.Lock()
	inflight := handler.requestAdmission.inflight
	handler.requestAdmission.mu.Unlock()
	if inflight == 0 {
		t.Fatal("ParseRequestForm() did not hold admission")
	}

	ReleaseRequestBody(ctx)
	handler.requestAdmission.mu.Lock()
	inflight = handler.requestAdmission.inflight
	handler.requestAdmission.mu.Unlock()
	if inflight != 0 {
		t.Fatalf("inflight after release = %d, want 0", inflight)
	}
}

func TestRequestBodySpoolRemovesTemporaryFile(t *testing.T) {
	spool, err := spoolRequestBody(nil, strings.NewReader("large body"), 64, 1)
	if err != nil {
		t.Fatalf("spoolRequestBody() error = %v", err)
	}
	if spool.file == nil {
		t.Fatal("spoolRequestBody() did not spill to disk")
	}
	name := spool.file.Name()
	if _, err = os.Stat(name); err != nil {
		t.Fatalf("temporary spool stat error = %v", err)
	}
	if err = spool.Close(); err != nil {
		t.Fatalf("spool Close() error = %v", err)
	}
	if _, err = os.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("temporary spool still exists after Close(): %v", err)
	}
}

func gzipBody(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, errWrite := w.Write(plain); errWrite != nil {
		t.Fatalf("gzip write: %v", errWrite)
	}
	if errClose := w.Close(); errClose != nil {
		t.Fatalf("gzip close: %v", errClose)
	}
	return buf.Bytes()
}

func zstdBody(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, errNew := zstd.NewWriter(&buf)
	if errNew != nil {
		t.Fatalf("zstd writer: %v", errNew)
	}
	if _, errWrite := w.Write(plain); errWrite != nil {
		t.Fatalf("zstd write: %v", errWrite)
	}
	if errClose := w.Close(); errClose != nil {
		t.Fatalf("zstd close: %v", errClose)
	}
	return buf.Bytes()
}

func newBodyRequest(t *testing.T, body []byte, encoding string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodPost, "/v1/test", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	return c, rec
}

func TestReadRequestBodyDecodesSupportedEncodings(t *testing.T) {
	plain := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

	for _, tc := range []struct {
		name     string
		encoding string
		body     []byte
	}{
		{name: "plain", encoding: "", body: plain},
		{name: "identity", encoding: "identity", body: plain},
		{name: "zstd", encoding: "zstd", body: zstdBody(t, plain)},
		{name: "gzip", encoding: "gzip", body: gzipBody(t, plain)},
		{name: "x-gzip", encoding: "x-gzip", body: gzipBody(t, plain)},
		{name: "gzip_upper", encoding: "GZIP", body: gzipBody(t, plain)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newBodyRequest(t, tc.body, tc.encoding)
			decoded, err := ReadRequestBody(c)
			if err != nil {
				t.Fatalf("ReadRequestBody: %v", err)
			}
			if !bytes.Equal(decoded, plain) {
				t.Fatalf("decoded = %q, want %q", decoded, plain)
			}
		})
	}
}

func TestReadRequestBodyGzipOverCap(t *testing.T) {
	plain := bytes.Repeat([]byte("a"), 1024)
	c, _ := newBodyRequest(t, gzipBody(t, plain), "gzip")
	c.Set(MaxRequestBodyBytesContextKey, int64(64))

	if _, err := ReadRequestBody(c); !IsRequestBodyTooLarge(err) {
		t.Fatalf("ReadRequestBody() error = %v (%T), want request body too large", err, err)
	}
}

func TestReadRequestBodyMalformedGzip(t *testing.T) {
	// A gzip-looking body that is not valid JSON and cannot be gunzipped must fail
	// rather than fall through as compressed bytes.
	c, _ := newBodyRequest(t, []byte{0x1f, 0x8b, 0x08, 0x00, 0xde, 0xad}, "gzip")
	if _, err := ReadRequestBody(c); err == nil {
		t.Fatalf("expected decode error for malformed gzip body")
	}
}

func TestReadRawRequestBodyContentLengthHint(t *testing.T) {
	payload := bytes.Repeat([]byte("A"), 1500*1024)

	t.Run("exact content length single buffer", func(t *testing.T) {
		c, _ := newBodyRequest(t, payload, "")
		got, err := ReadRawRequestBody(c)
		if err != nil {
			t.Fatalf("ReadRawRequestBody: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("got %d bytes, want %d bytes", len(got), len(payload))
		}

		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				got, errRead := readAllWithContentLengthHint(bytes.NewReader(payload), int64(len(payload)), 0)
				if errRead != nil || len(got) != len(payload) {
					b.Fatalf("read failed: len=%d err=%v", len(got), errRead)
				}
			}
		})
		if res.AllocedBytesPerOp() > int64(len(payload))+64*1024 {
			t.Fatalf("readAllWithContentLengthHint allocated %d B/op for %d byte payload", res.AllocedBytesPerOp(), len(payload))
		}
	})

	t.Run("chunked unknown content length", func(t *testing.T) {
		c, _ := newBodyRequest(t, payload[:1024], "")
		c.Request.ContentLength = -1
		got, err := ReadRawRequestBody(c)
		if err != nil {
			t.Fatalf("ReadRawRequestBody: %v", err)
		}
		if !bytes.Equal(got, payload[:1024]) {
			t.Fatalf("got %d bytes, want 1024", len(got))
		}
	})

	t.Run("spoofed huge content length is capped safely", func(t *testing.T) {
		small := []byte("hello")
		got, err := readAllWithContentLengthHint(bytes.NewReader(small), 1<<40, 1024)
		if err != nil {
			t.Fatalf("readAllWithContentLengthHint: %v", err)
		}
		if !bytes.Equal(got, small) {
			t.Fatalf("got %q, want %q", got, small)
		}
	})

	t.Run("body larger than content length hint still reads completely", func(t *testing.T) {
		full := bytes.Repeat([]byte("x"), 4096)
		got, err := readAllWithContentLengthHint(bytes.NewReader(full), 128, 0)
		if err != nil {
			t.Fatalf("readAllWithContentLengthHint: %v", err)
		}
		if !bytes.Equal(got, full) {
			t.Fatalf("got %d bytes, want %d", len(got), len(full))
		}
	})

	t.Run("nil body matches GetRawData error", func(t *testing.T) {
		c, _ := newBodyRequest(t, nil, "")
		c.Request.Body = nil
		if _, err := ReadRawRequestBody(c); err == nil {
			t.Fatal("expected error for nil request body")
		}
	})
}

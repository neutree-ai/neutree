package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const uploadPath = "/workspace/ws/endpoint/ep/v1/audio/transcriptions"

func TestMultipartStreamsAfterModel(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	file := bytes.Repeat([]byte{0, 1, 2, 255}, sniffBytes/4+1)
	started := make(chan struct{})
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "speech", r.Header.Get(internal+"Model"))
		m, err := r.MultipartReader()
		require.NoError(t, err)
		for _, want := range [][]byte{file, []byte("speech")} {
			part, err := m.NextPart()
			require.NoError(t, err)
			got, err := io.ReadAll(part)
			require.NoError(t, err)
			require.True(t, bytes.Equal(want, got), "corrupt multipart replay")
		}
		tail, err := m.NextPart()
		require.NoError(t, err)
		_, err = io.CopyN(io.Discard, tail, 8192)
		require.NoError(t, err)
		close(started)
		got, err := io.ReadAll(tail)
		require.NoError(t, err)
		require.Equal(t, strings.Repeat("x", 8192)+"end", string(got))
		fmt.Fprint(w, "{}")
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	app.Options.MultipartModelTimeout = 200 * time.Millisecond
	front := httptest.NewServer(app)
	defer front.Close()
	body, upload := io.Pipe()
	defer upload.Close()
	form := multipart.NewWriter(upload)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", front.URL+uploadPath, body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", form.FormDataContentType())
	status := make(chan int, 1)
	go func() {
		resp, err := front.Client().Do(req)
		if err != nil {
			status <- 0
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		status <- resp.StatusCode
	}()
	part, err := form.CreateFormFile("file", "sample")
	require.NoError(t, err)
	_, err = part.Write(file)
	require.NoError(t, err)
	require.NoError(t, form.WriteField("model", "speech"))
	tail, err := form.CreateFormField("tail")
	require.NoError(t, err)
	_, err = io.WriteString(tail, strings.Repeat("x", 16384))
	require.NoError(t, err)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("upstream waited for the entire upload")
	}
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files, "prefix file survived replay")
	time.Sleep(app.Options.MultipartModelTimeout + 30*time.Millisecond)
	_, err = io.WriteString(tail, "end")
	require.NoError(t, err)
	require.NoError(t, form.Close())
	require.NoError(t, upload.Close())
	require.Equal(t, 200, <-status)
}

type uploadHook func(*RequestContext) error

func (f uploadHook) OnRequest(rc *RequestContext) error { return f(rc) }

func TestMultipartPrefixGuards(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	app := appFor(t, "", "--multipart-spill-slots=1")
	var prefix bytes.Buffer
	m := multipart.NewWriter(&prefix)
	part, err := m.CreateFormFile("file", "clip")
	require.NoError(t, err)
	_, err = part.Write(make([]byte, sniffBytes+64))
	require.NoError(t, err)
	require.NoError(t, m.WriteField("model", "speech"))
	require.NoError(t, m.Close())
	entered, release := make(chan struct{}), make(chan struct{})
	app.Plugins = []Plugin{func(*IngressContext) any {
		return uploadHook(func(rc *RequestContext) error {
			if rc.Request.Header.Get("Hold") != "" {
				close(entered)
				<-release
			}
			return &HTTPError{Status: 403, Code: "denied", Message: "denied"}
		})
	}}
	send := func(payload []byte, media string, hold bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, uploadPath, bytes.NewReader(payload))
		r.Header.Set("Content-Type", media)
		if hold {
			r.Header.Set("Hold", "1")
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		return rec
	}
	app.Options.MultipartPrefixLimit = sniffBytes + 1
	rec := send(prefix.Bytes(), m.FormDataContentType(), false)
	require.Equal(t, 413, rec.Code)
	require.Contains(t, rec.Body.String(), "size_limit")
	app.Options.MultipartPrefixLimit = int64(prefix.Len())
	finished := make(chan int, 1)
	go func() { finished <- send(prefix.Bytes(), m.FormDataContentType(), true).Code }()
	select {
	case <-entered:
	case code := <-finished:
		t.Fatalf("request failed before hook: %d", code)
	}
	busy := send(prefix.Bytes(), m.FormDataContentType(), false)
	var small bytes.Buffer
	fast := multipart.NewWriter(&small)
	require.NoError(t, fast.WriteField("model", "fast"))
	require.NoError(t, fast.Close())
	fastResult := send(small.Bytes(), fast.FormDataContentType(), false)
	close(release)
	require.Equal(t, 403, fastResult.Code, "fast path must reach the hook even when the spill slot is occupied")
	require.Equal(t, 503, busy.Code)
	require.Equal(t, 403, <-finished)
	require.Equal(t, 403, send(prefix.Bytes(), m.FormDataContentType(), false).Code)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestMultipartSlowPrefix(t *testing.T) {
	for _, tc := range []struct{ name, durationFlag string }{
		{"preview", "--multipart-model-timeout-seconds=0.15"}, {"total", "--total-timeout-seconds=0.15"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := appFor(t, "", tc.durationFlag)
			front := httptest.NewServer(app)
			defer front.Close()
			conn, err := net.Dial("tcp", front.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
			// Leave the chunked body open while the server is scanning a file.
			chunk := "--test\r\nContent-Disposition: form-data; name=file\r\n\r\n" + strings.Repeat("x", sniffBytes+1)
			_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\nContent-Type: multipart/form-data; boundary=test\r\n\r\n%x\r\n%s\r\n", uploadPath, len(chunk), chunk)
			require.NoError(t, err)
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, 408, resp.StatusCode)
		})
	}

}

func TestMultipartFirstModel(t *testing.T) {
	for _, fields := range [][]string{nil, {" ", "valid"}} {
		var b bytes.Buffer
		m := multipart.NewWriter(&b)
		for _, model := range fields {
			require.NoError(t, m.WriteField("model", model))
		}
		require.NoError(t, m.Close())
		req := httptest.NewRequest(http.MethodPost, uploadPath, &b)
		req.Header.Set("Content-Type", m.FormDataContentType())
		rec := httptest.NewRecorder()
		appFor(t, "").ServeHTTP(rec, req)
		require.Equal(t, 400, rec.Code)
	}
}

func TestMultipartGuardsBeforeForwarding(t *testing.T) {
	var src bytes.Buffer
	mw := multipart.NewWriter(&src)
	mw.WriteField("model", "good")
	f, _ := mw.CreateFormFile("audio", "clip.raw")
	f.Write(bytes.Repeat([]byte("x"), sniffBytes+32))
	mw.WriteField("model", "bad")
	mw.Close()
	var normalized bytes.Buffer
	err := normalizeMultipart(&src, mw.Boundary(), multipart.NewWriter(&normalized))
	if err == nil || bytes.Count(normalized.Bytes(), []byte(`name="model"`)) != 1 || bytes.Contains(normalized.Bytes(), []byte("\r\nbad\r\n")) {
		t.Fatal("late model escaped validation", err)
	}
}

func TestMultipartScope(t *testing.T) {
	const prefix = "/workspace/ws/endpoint/ep"

	buildMultipart := func(t *testing.T, model string) ([]byte, string) {
		t.Helper()
		var b bytes.Buffer
		m := multipart.NewWriter(&b)
		part, err := m.CreateFormFile("file", "sample.bin")
		require.NoError(t, err)
		_, err = part.Write([]byte("raw-payload-bytes"))
		require.NoError(t, err)
		if model != "" {
			require.NoError(t, m.WriteField("model", model))
		}
		require.NoError(t, m.Close())
		return b.Bytes(), m.FormDataContentType()
	}

	t.Run("audio transcriptions with model is managed", func(t *testing.T) {
		var gotModel string
		kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotModel = r.Header.Get(internal + "Model")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"text":"ok"}`)
		}))
		defer kong.Close()

		s := appFor(t, kong.URL)
		logs := make(recordSink, 1)
		s.Sink = logs

		payload, contentType := buildMultipart(t, "whisper-1")
		req := httptest.NewRequest(http.MethodPost, prefix+"/v1/audio/transcriptions", bytes.NewReader(payload))
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "whisper-1", gotModel)
		record := <-logs
		require.Equal(t, "whisper-1", record["ai"].(Record)["trace"].(Record)["request_model"])
	})

	t.Run("audio transcriptions without model returns 400", func(t *testing.T) {
		kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("upstream should not be called")
		}))
		defer kong.Close()

		s := appFor(t, kong.URL)
		payload, contentType := buildMultipart(t, "")
		req := httptest.NewRequest(http.MethodPost, prefix+"/v1/audio/transcriptions", bytes.NewReader(payload))
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	for _, suffix := range []string{"/v1/files", "/v1/custom/predict"} {
		t.Run("passthrough "+suffix+" without model", func(t *testing.T) {
			var gotBody []byte
			var gotContentType string
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var err error
				gotBody, err = io.ReadAll(r.Body)
				require.NoError(t, err)
				gotContentType = r.Header.Get("Content-Type")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"ok":true}`)
			}))
			defer kong.Close()

			s := appFor(t, kong.URL)
			payload, contentType := buildMultipart(t, "")
			req := httptest.NewRequest(http.MethodPost, prefix+suffix, bytes.NewReader(payload))
			req.Header.Set("Content-Type", contentType)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, contentType, gotContentType)
			require.Equal(t, payload, gotBody)
		})
	}
}

package proxy

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	sniffBytes = 256 << 10
	modelField = "model"
)

// The scanner owns the prefix until the normalizer takes over. Request cleanup
// joins the normalizer before closing any remaining file.
type multipartPrefix struct {
	memory    bytes.Buffer
	file      *os.File
	slots     chan struct{}
	threshold int
}

func (p *multipartPrefix) Write(b []byte) (int, error) {
	if p.file == nil {
		if p.memory.Len()+len(b) <= p.threshold {
			return p.memory.Write(b)
		}
		select {
		case p.slots <- struct{}{}:
		default:
			return 0, &HTTPError{Status: 503, Code: "multipart_busy", Message: "multipart upload slots are full"}
		}

		file, err := os.CreateTemp("", "neutree-multipart-*")
		if err != nil {
			<-p.slots
			return 0, err
		}

		p.file = file
		if _, err := p.memory.WriteTo(file); err != nil {
			return 0, err
		}

		p.memory = bytes.Buffer{}
	}

	return p.file.Write(b)
}

func (p *multipartPrefix) Read(b []byte) (int, error) {
	if p.file == nil {
		return p.memory.Read(b)
	}

	n, err := p.file.Read(b)
	if err == io.EOF {
		p.close()
	}

	return n, err
}

func (p *multipartPrefix) close() {
	if p.file != nil {
		_ = p.file.Close()
		_ = os.Remove(p.file.Name())
		p.file = nil
		<-p.slots
	}
}

func (s *Server) prepareMultipart(w http.ResponseWriter, x *exchange, out *http.Request, boundary string) error {
	body := out.Body
	prefix := &multipartPrefix{slots: s.spillSlots, threshold: s.Options.MultipartSpillThreshold}
	x.Defer(prefix.close)

	controller := http.NewResponseController(w)
	total, _ := out.Context().Deadline()
	end := time.Now().Add(s.Options.MultipartModelTimeout)

	if !total.IsZero() && total.Before(end) {
		end = total
	}

	if err := controller.SetReadDeadline(end); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	// Only probe for an extra byte if the parser actually needs more than the
	// limit. This preserves read-ahead and accepts a model ending at the limit.
	preview := io.MultiReader(io.LimitReader(body, s.Options.MultipartPrefixLimit), http.MaxBytesReader(nil, body, 0))

	model, err := findMultipartModel(io.TeeReader(preview, prefix), boundary)
	if err != nil {
		// Stop net/http from draining a still-open upload before sending the error.
		_ = controller.SetReadDeadline(time.Now())
		var limit *http.MaxBytesError
		var timeout net.Error
		var typed *HTTPError
		var disk *os.PathError

		switch {
		case errors.As(err, &limit):
			return &HTTPError{Status: 413, Code: "size_limit", Message: "multipart model exceeds prefix limit"}
		case errors.As(err, &timeout) && timeout.Timeout():
			return &HTTPError{Status: 408, Code: "request_timeout", Message: "timed out reading multipart model"}
		case errors.As(err, &disk):
			return &HTTPError{Status: 503, Code: "multipart_storage", Message: "cannot buffer multipart upload"}
		case errors.As(err, &typed):
			return err
		default:
			return bad(err)
		}
	}

	if err := controller.SetReadDeadline(total); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}

	if prefix.file != nil {
		if _, err := prefix.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	done := make(chan struct{})

	x.Defer(func() {
		_ = pr.Close()
		select {
		case <-done:
		default:
			// Wake either a blocked socket read or a pipe write on early return.
			_ = controller.SetReadDeadline(time.Now())
			_ = body.Close()

			<-done
		}
	})

	go func() {
		err := normalizeMultipart(io.MultiReader(prefix, body), boundary, writer)
		prefix.close()
		close(done)

		_ = pw.CloseWithError(err)
	}()

	out.Body = pr
	out.ContentLength = -1
	out.Header.Set("Content-Type", writer.FormDataContentType())
	out.Header.Del("Content-Length")

	x.Model = model

	if x.traceLimit > 0 {
		x.requestBody = []byte("[multipart/form-data]")
	}

	return nil
}

func findMultipartModel(src io.Reader, boundary string) (string, error) {
	reader := multipart.NewReader(src, boundary)

	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			return "", errors.New("missing multipart model")
		}

		if err != nil {
			return "", err
		}

		name, err := partName(part)
		if err != nil {
			return "", err
		}

		if name != modelField {
			// NextRawPart discards unread parts but ignores their read errors.
			if _, err := io.Copy(io.Discard, part); err != nil {
				return "", err
			}

			continue
		}

		b, err := io.ReadAll(io.LimitReader(part, 4097))
		if err != nil {
			return "", err
		}

		if part.FileName() != "" || len(b) > 4096 || !validModel(string(b)) {
			return "", errors.New("invalid multipart model")
		}

		return string(b), nil
	}
}

func normalizeMultipart(src io.Reader, boundary string, writer *multipart.Writer) error {
	reader := multipart.NewReader(src, boundary)
	seen := false
	buf := make([]byte, 32<<10)

	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			return writer.Close()
		}

		if err != nil {
			return err
		}

		name, err := partName(part)
		if err != nil {
			return err
		}

		if name == modelField {
			if seen {
				return bad(errors.New("duplicate multipart model"))
			}

			seen = true
		}

		dst, err := writer.CreatePart(part.Header)
		if err != nil {
			return err
		}

		if _, err := io.CopyBuffer(dst, part, buf); err != nil {
			return err
		}
	}
}

// Use one unambiguous part name on both parses. Alternative dispositions or
// transfer encodings could cause a backend to interpret a different model.
func partName(p *multipart.Part) (string, error) {
	values := p.Header.Values("Content-Disposition")
	if len(values) != 1 {
		return "", bad(errors.New("expected one multipart disposition"))
	}

	kind, params, err := mime.ParseMediaType(values[0])
	if err != nil || kind != "form-data" || params["name"] == "" {
		return "", bad(errors.New("invalid multipart disposition"))
	}

	if params["name"] == modelField && p.Header.Get("Content-Transfer-Encoding") != "" {
		return "", bad(errors.New("encoded model field"))
	}

	return params["name"], nil
}

func validModel(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

// Package logsink turns LogSink resources into a Vector config fragment, delivers
// it next to the built-in Vector config, and reads back how each sink is doing.
package logsink

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/pkg/errors"
	"gopkg.in/yaml.v3"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

const (
	// ConfigFileName is the rendered config, credentials included: a file in
	// ConfigDirName under Docker Compose, a Secret key in Kubernetes.
	ConfigFileName = "logsinks.yaml"
	ConfigDirName  = "logsinks"
	// legacySecretsDirName is where older releases keep credentials.
	legacySecretsDirName = "logsink-secrets"

	// TraceInput is the built-in transform every external sink reads from.
	TraceInput = "prepare_trace_payload"

	componentPrefix = "logsink_"

	// Vector's disk buffer stops accepting events at max_size minus one data
	// file (128MiB, fixed), so this is added to make spec.buffer.max_size the
	// usable capacity. See DEFAULT_MAX_DATA_FILE_SIZE and the
	// "max_buffer_size - max_data_file_size" note in
	// lib/vector-buffers/src/variants/disk_v2/common.rs.
	diskBufferDataFileSize int64 = 128 << 20

	// Same as the built-in ai_trace_victorialogs sink, so records are identical.
	victoriaLogsInsertQuery = "_stream_fields=workspace,endpoint_type,endpoint_name&_time_field=timestamp"
)

var (
	nameRegexp        = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	componentIDRegexp = regexp.MustCompile(`^` + componentPrefix + `[-a-z0-9_]+$`)
)

// NewComponentID returns a fresh Vector sink ID for one activation of a LogSink.
// Vector keeps a removed sink running until it drains, holding the lock on its
// disk buffer dir; re-adding the same ID meanwhile fails the whole reload
// (vectordotdev/vector#18831), so a re-added sink must not reuse an old ID.
func NewComponentID(name string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) //nolint:errcheck

	// Vector rejects '.' in component IDs.
	return componentPrefix + strings.ReplaceAll(name, ".", "_") + "_" + hex.EncodeToString(b)
}

// ValidComponentID reports whether id can be used as a log sink's Vector sink ID.
func ValidComponentID(id string) bool {
	return componentIDRegexp.MatchString(id)
}

// Validate rejects a spec that would make Vector refuse the whole config. One
// invalid sink must not block the others, so it is excluded from rendering.
func Validate(sink *v1.LogSink) error {
	if sink.Metadata == nil || !nameRegexp.MatchString(sink.Metadata.Name) {
		return errors.New("metadata.name is invalid")
	}

	return ValidateSpec(sink.Spec)
}

// ValidateSpec is Validate without the name check, for a spec not yet saved.
func ValidateSpec(spec *v1.LogSinkSpec) error {
	if spec == nil {
		return errors.New("spec is required")
	}

	var err error

	switch spec.Type {
	case v1.LogSinkTypeVictoriaLogs:
		err = validateVictoriaLogs(spec.VictoriaLogs)
	case v1.LogSinkTypeS3:
		err = validateS3(spec.S3)
	default:
		err = errors.Errorf("unsupported spec.type %q", spec.Type)
	}

	if err != nil {
		return err
	}

	// Vector looks for secret references in every string and refuses the whole
	// config when one names an unknown backend.
	b, err := json.Marshal(spec)
	if err != nil {
		return errors.Wrap(err, "spec is invalid")
	}

	if bytes.Contains(b, []byte("SECRET[")) {
		return errors.New(`spec must not contain "SECRET["`)
	}

	if spec.Buffer.GetMaxSize() < v1.LogSinkBufferMinMaxSize {
		return errors.Errorf("spec.buffer.max_size must be at least %d", v1.LogSinkBufferMinMaxSize)
	}

	return nil
}

func validateVictoriaLogs(vl *v1.VictoriaLogsSinkSpec) error {
	if vl == nil {
		return errors.New("spec.victorialogs is required")
	}

	u, err := url.Parse(vl.URL)
	if err != nil {
		return errors.Wrap(err, "spec.victorialogs.url is invalid")
	}

	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("spec.victorialogs.url must be an http(s) URL with a host")
	}

	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("spec.victorialogs.url must not contain a query or fragment")
	}

	if vl.TimeoutSeconds < 0 {
		return errors.New("spec.victorialogs.timeout_seconds must not be negative")
	}

	// Vector rejects the whole reload on an unparsable CA, taking every other
	// sink's change down with it, so keep such a sink out of the config.
	if vl.CACert != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(vl.CACert)) {
		return errors.New("spec.victorialogs.ca_cert contains no valid PEM certificate")
	}

	if vl.Auth != nil {
		switch vl.Auth.Type {
		case "", v1.LogSinkAuthTypeNone:
		case v1.LogSinkAuthTypeBasic:
			if vl.Auth.Username == "" {
				return errors.New("spec.victorialogs.auth.username is required for basic auth")
			}
		case v1.LogSinkAuthTypeBearer:
			if vl.Auth.Token == "" {
				return errors.New("spec.victorialogs.auth.token is required for bearer auth")
			}
		default:
			return errors.Errorf("unsupported spec.victorialogs.auth.type %q", vl.Auth.Type)
		}
	}

	// VictoriaLogs splits extra_fields on ',' and the first '='.
	for k, v := range vl.ExtraFields {
		if k == "" || strings.ContainsAny(k, ",=") {
			return errors.Errorf("spec.victorialogs.extra_fields key %q is invalid", k)
		}

		if strings.Contains(v, ",") {
			return errors.Errorf("spec.victorialogs.extra_fields value of %q must not contain ','", k)
		}
	}

	return nil
}

func validateS3(s3 *v1.S3SinkSpec) error {
	if s3 == nil {
		return errors.New("spec.s3 is required")
	}

	if s3.Endpoint != "" {
		u, err := url.Parse(s3.Endpoint)
		if err != nil {
			return errors.Wrap(err, "spec.s3.endpoint is invalid")
		}

		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("spec.s3.endpoint must be an http(s) URL with a host")
		}

		if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return errors.New("spec.s3.endpoint must not contain credentials, a query or a fragment")
		}
	}

	if strings.TrimSpace(s3.Region) == "" {
		return errors.New("spec.s3.region is required")
	}

	if strings.TrimSpace(s3.Bucket) == "" {
		return errors.New("spec.s3.bucket is required")
	}

	if err := validateKeyPrefix(s3.KeyPrefix); err != nil {
		return err
	}

	switch s3.Compression {
	case "", v1.LogSinkS3CompressionGzip, v1.LogSinkS3CompressionZstd, v1.LogSinkS3CompressionNone:
	default:
		return errors.Errorf("unsupported spec.s3.compression %q", s3.Compression)
	}

	if s3.FlushIntervalSeconds < 0 {
		return errors.New("spec.s3.flush_interval_seconds must be positive")
	}

	if s3.Auth == nil || s3.Auth.AccessKeyID == "" || s3.Auth.SecretAccessKey == "" {
		return errors.New("spec.s3.auth.access_key_id and spec.s3.auth.secret_access_key are required")
	}

	return nil
}

// validateKeyPrefix allows strftime placeholders but no Vector field
// templates: the connection test writes under the prefix's static part.
func validateKeyPrefix(prefix string) error {
	if strings.Contains(prefix, "{{") || strings.Contains(prefix, "}}") {
		return errors.New("spec.s3.key_prefix must not contain {{ }} templates")
	}

	return nil
}

// KeyPrefixStatic returns the part of the key prefix before the first
// strftime placeholder.
func KeyPrefixStatic(prefix string) string {
	if i := strings.IndexByte(prefix, '%'); i >= 0 {
		return prefix[:i]
	}

	return prefix
}

// SpecHash fingerprints everything a connection test depends on, secrets included.
func SpecHash(sink *v1.LogSink) string {
	b, _ := json.Marshal(sink.Spec) //nolint:errcheck

	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

// Rendered is what gets delivered to Vector.
type Rendered struct {
	// Content is the Vector config fragment. It holds credentials, so never log it.
	Content []byte
}

const retryMarker = "# retry: "

// WithRetry marks the content so that delivering it again is a change Vector
// notices, which makes Vector retry a rejected reload.
// Syncers ignore the marker otherwise, so a restarted controller rendering
// without it does not rewrite the file.
func (r *Rendered) WithRetry(marker string) *Rendered {
	header, rest := splitHeader(r.Content)

	content := make([]byte, 0, len(r.Content)+len(retryMarker)+len(marker)+1)
	content = append(content, header...)
	content = append(content, retryMarker+marker+"\n"...)
	content = append(content, rest...)

	return &Rendered{Content: content}
}

// UpToDate reports whether current needs no rewrite to become want.
func UpToDate(current, want []byte) bool {
	return bytes.Equal(current, want) || bytes.Equal(stripRetry(current), want)
}

// splitHeader splits after the "# content-hash:" line, the end of the header Render writes.
func splitHeader(content []byte) ([]byte, []byte) {
	i := bytes.Index(content, []byte("# content-hash: "))
	if i < 0 {
		return nil, content
	}

	end := bytes.IndexByte(content[i:], '\n')
	if end < 0 {
		return content, nil
	}

	return content[:i+end+1], content[i+end+1:]
}

func stripRetry(content []byte) []byte {
	header, rest := splitHeader(content)
	if !bytes.HasPrefix(rest, []byte(retryMarker)) {
		return content
	}

	end := bytes.IndexByte(rest, '\n')
	if end < 0 {
		return header
	}

	return append(append([]byte(nil), header...), rest[end+1:]...)
}

// Render builds the Vector config fragment for sinks that already passed Validate and carry
// a component ID in status.component_id.
func Render(sinks []*v1.LogSink) (*Rendered, error) {
	vectorSinks := map[string]interface{}{}

	for _, s := range sinks {
		if s.Status == nil || !ValidComponentID(s.Status.ComponentID) {
			return nil, errors.Errorf("log sink %s has no valid component ID", s.Metadata.Name)
		}

		vectorSinks[s.Status.ComponentID] = renderSink(s)
	}

	doc := map[string]interface{}{}
	if len(vectorSinks) > 0 {
		doc["sinks"] = vectorSinks
	}

	var body bytes.Buffer

	if len(doc) > 0 {
		enc := yaml.NewEncoder(&body)
		enc.SetIndent(2)

		if err := enc.Encode(doc); err != nil {
			return nil, errors.Wrap(err, "failed to marshal log sink config")
		}

		if err := enc.Close(); err != nil {
			return nil, errors.Wrap(err, "failed to marshal log sink config")
		}
	}

	content := fmt.Sprintf("# Managed by neutree-core from LogSink resources. Do not edit.\n# content-hash: %x\n%s",
		sha256.Sum256(body.Bytes()), body.String())

	return &Rendered{Content: []byte(content)}, nil
}

func renderSink(s *v1.LogSink) map[string]interface{} {
	var sink map[string]interface{}

	if s.Spec.Type == v1.LogSinkTypeS3 {
		sink = renderS3(s.Spec.S3)
	} else {
		sink = renderVictoriaLogs(s.Spec.VictoriaLogs)
	}

	sink["inputs"] = []string{TraceInput}
	sink["buffer"] = map[string]interface{}{
		"type":      "disk",
		"max_size":  s.Spec.Buffer.GetMaxSize() + diskBufferDataFileSize,
		"when_full": "drop_newest",
	}

	return sink
}

// renderS3 writes NDJSON objects named <key_prefix><unix-seconds>-<uuid>.<ext>,
// where Vector derives the extension from the compression (log.gz, log.zst, log).
func renderS3(s3 *v1.S3SinkSpec) map[string]interface{} {
	sink := map[string]interface{}{
		"type":             "aws_s3",
		"region":           s3.Region,
		"bucket":           s3.Bucket,
		"key_prefix":       s3.GetKeyPrefix(),
		"force_path_style": s3.UsePathStyle(),
		"compression":      s3.GetCompression(),
		"encoding":         map[string]interface{}{"codec": "json"},
		"framing":          map[string]interface{}{"method": "newline_delimited"},
		"batch":            map[string]interface{}{"timeout_secs": s3.GetFlushIntervalSeconds()},
		"auth": map[string]interface{}{
			"access_key_id":     s3.Auth.AccessKeyID,
			"secret_access_key": s3.Auth.SecretAccessKey,
		},
	}

	if s3.Endpoint != "" {
		sink["endpoint"] = strings.TrimSuffix(s3.Endpoint, "/")
	}

	return sink
}

func renderVictoriaLogs(vl *v1.VictoriaLogsSinkSpec) map[string]interface{} {
	uri := strings.TrimSuffix(vl.URL, "/") + "/insert/jsonline?" + victoriaLogsInsertQuery

	if len(vl.ExtraFields) > 0 {
		keys := make([]string, 0, len(vl.ExtraFields))
		for k := range vl.ExtraFields {
			keys = append(keys, k)
		}

		sort.Strings(keys)

		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, k+"="+vl.ExtraFields[k])
		}

		uri += "&extra_fields=" + url.QueryEscape(strings.Join(pairs, ","))
	}

	request := map[string]interface{}{
		"headers": map[string]interface{}{"Content-Type": "application/stream+json"},
	}
	if vl.TimeoutSeconds > 0 {
		request["timeout_secs"] = vl.TimeoutSeconds
	}

	sink := map[string]interface{}{
		"type":        "http",
		"uri":         literalURI(uri),
		"method":      "post",
		"encoding":    map[string]interface{}{"codec": "json"},
		"framing":     map[string]interface{}{"method": "newline_delimited"},
		"compression": "none",
		"request":     request,
		"batch":       map[string]interface{}{"max_events": 100, "timeout_secs": 1},
	}

	if vl.Auth != nil {
		switch vl.Auth.Type {
		case v1.LogSinkAuthTypeBasic:
			sink["auth"] = map[string]interface{}{
				"strategy": "basic",
				"user":     vl.Auth.Username,
				"password": vl.Auth.Password,
			}
		case v1.LogSinkAuthTypeBearer:
			sink["auth"] = map[string]interface{}{
				"strategy": "bearer",
				"token":    vl.Auth.Token,
			}
		}
	}

	tls := map[string]interface{}{}

	if vl.CACert != "" {
		tls["ca_file"] = vl.CACert // Vector also accepts inline PEM here.
	}

	if vl.InsecureSkipVerify {
		tls["verify_certificate"] = false
		tls["verify_hostname"] = false
	}

	if len(tls) > 0 {
		sink["tls"] = tls
	}

	return sink
}

// literalURI stops Vector from expanding strftime specifiers and {{ field }} in
// a URI. Vector only unescapes "%%" next to a real specifier, so a constant one
// (the time zone) goes into the fragment, which is not sent.
func literalURI(uri string) string {
	escaped := strings.NewReplacer("%", "%%", "{", "%%7B", "}", "%%7D").Replace(uri)
	if escaped == uri {
		return uri
	}

	return escaped + "#%Z"
}

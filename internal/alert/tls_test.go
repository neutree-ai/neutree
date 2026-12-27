package alert

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func tlsServerCA(srv *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

func TestWebhookClientsCacheByTLSSettings(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	ca := tlsServerCA(srv)
	clients := NewWebhookClients(nil)

	get := func(hook *v1.AlertReceiverWebhookSpec) *http.Client {
		c, err := clients.For(hook)
		require.NoError(t, err)

		return c
	}

	plain := get(nil)
	assert.Same(t, plain, get(&v1.AlertReceiverWebhookSpec{URL: "https://a"}), "no TLS options share one client")
	assert.Same(t, plain, get(&v1.AlertReceiverWebhookSpec{URL: "https://b", CACert: "  \n"}))

	withCA := get(&v1.AlertReceiverWebhookSpec{URL: "https://a", CACert: ca})
	assert.NotSame(t, plain, withCA)
	assert.Same(t, withCA, get(&v1.AlertReceiverWebhookSpec{URL: "https://c", CACert: ca}), "the same bundle shares a client")

	insecure := get(&v1.AlertReceiverWebhookSpec{InsecureSkipVerify: true})
	assert.NotSame(t, plain, insecure)
	assert.NotSame(t, withCA, insecure)
	assert.Same(t, insecure, get(&v1.AlertReceiverWebhookSpec{InsecureSkipVerify: true, CACert: ca}),
		"skipping verification makes the bundle irrelevant")

	_, err := clients.For(&v1.AlertReceiverWebhookSpec{CACert: "not a certificate"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.webhook.ca_cert")
}

func TestWebhookClientsBounded(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	clients := NewWebhookClients(nil)
	ca := tlsServerCA(srv)

	for i := 0; i <= maxWebhookClients; i++ {
		_, err := clients.For(&v1.AlertReceiverWebhookSpec{CACert: ca + string(rune('a'+i%26)) + string(rune('a'+i/26))})
		require.NoError(t, err)
	}

	assert.LessOrEqual(t, len(clients.clients), maxWebhookClients)
}

func TestDeliverTLS(t *testing.T) {
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()

	deliver := func(policy *AddressPolicy, hook *v1.AlertReceiverWebhookSpec) (Outcome, error) {
		hook.URL = srv.URL + "/hook"
		n := testNotification(t, EventFiring)
		n.Webhook = hook

		client, err := NewWebhookClients(policy).For(hook)
		require.NoError(t, err)

		return Deliver(context.Background(), client, n, "", time.Now())
	}

	outcome, err := deliver(loopbackPolicy(), &v1.AlertReceiverWebhookSpec{})
	assert.Equal(t, Dead, outcome, "an untrusted certificate cannot pass on a retry")
	require.Error(t, err)
	assert.True(t, isCertificateError(err), "got %v", err)
	assert.Zero(t, hits)

	outcome, err = deliver(loopbackPolicy(), &v1.AlertReceiverWebhookSpec{CACert: tlsServerCA(srv)})
	require.NoError(t, err)
	assert.Equal(t, Delivered, outcome)
	assert.Equal(t, 1, hits)

	outcome, err = deliver(loopbackPolicy(), &v1.AlertReceiverWebhookSpec{InsecureSkipVerify: true})
	require.NoError(t, err)
	assert.Equal(t, Delivered, outcome)
	assert.Equal(t, 2, hits)

	// The address check still runs on every connection with TLS options set.
	for _, hook := range []*v1.AlertReceiverWebhookSpec{{CACert: tlsServerCA(srv)}, {InsecureSkipVerify: true}} {
		outcome, err = deliver(nil, hook)
		assert.Equal(t, Dead, outcome)

		var blocked *blockedAddressError
		require.ErrorAs(t, err, &blocked)
	}

	assert.Equal(t, 2, hits)
}

func TestIsCertificateError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	for name, config := range map[string]*tls.Config{
		"unknown CA": {},
		"wrong host": {RootCAs: roots, ServerName: "other.test"},
		"expired":    {RootCAs: roots, Time: func() time.Time { return srv.Certificate().NotAfter.Add(time.Hour) }},
	} {
		resp, err := newWebhookClient(loopbackPolicy(), config).Get(srv.URL) //nolint:noctx
		if err == nil {
			resp.Body.Close()
		}

		assert.True(t, isCertificateError(err), "%s: got %v", name, err)
	}

	_, err := newWebhookClient(loopbackPolicy(), nil).Get("http://127.0.0.1:1") //nolint:noctx,bodyclose
	require.Error(t, err)
	assert.False(t, isCertificateError(err), "got %v", err)
}

func TestDeliverTLSHostnameMismatchIsDead(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	// The test certificate names 127.0.0.1 and example.com, not localhost.
	hook := &v1.AlertReceiverWebhookSpec{URL: "https://localhost:" + srv.URL[len("https://127.0.0.1:"):] + "/hook", CACert: tlsServerCA(srv)}
	n := testNotification(t, EventFiring)
	n.Webhook = hook

	client, err := NewWebhookClients(loopbackPolicy()).For(hook)
	require.NoError(t, err)

	outcome, err := Deliver(context.Background(), client, n, "", time.Now())
	if err != nil && !isCertificateError(err) {
		t.Skipf("localhost did not reach the server: %v", err)
	}

	assert.Equal(t, Dead, outcome)
	assert.Contains(t, err.Error(), "certificate")
}

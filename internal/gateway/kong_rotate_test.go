package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"

	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

// keyAuthServer is a Kong stub whose consumer consumer-1 holds the key-auth
// credentials currentKeyAuths. It records the key-auth writes only.
func keyAuthServer(t *testing.T, currentKeyAuths string) (*httptest.Server, *[]string) {
	var writes []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/consumers" && r.URL.Query().Get("custom_id") == "key-1":
			_, _ = w.Write([]byte(`{"data":[{"id":"consumer-1","custom_id":"key-1"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/consumers/consumer-1/key-auth":
			_, _ = w.Write([]byte(`{"data":[` + currentKeyAuths + `]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/consumers/consumer-1/key-auth":
			var body kong.KeyAuth
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			writes = append(writes, "POST key-auth "+*body.Key)
			_, _ = w.Write([]byte(`{"id":"ka-new","key":"` + *body.Key + `"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/consumers/consumer-1/key-auth/"):
			writes = append(writes, "DELETE "+r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/consumers/consumer-1/acls":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/consumers/consumer-1/plugins":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/plugins/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/plugins":
			_, _ = w.Write([]byte(`{"id":"p-1"}`))
		default:
			t.Fatalf("unexpected Kong request: %s %s", r.Method, r.URL.String())
		}
	}))

	return server, &writes
}

// After a rotation the consumer still holds the old value; sync removes every
// credential that is not the key's current value.
func TestSyncAPIKeyRemovesRotatedOutCredentials(t *testing.T) {
	cases := []struct {
		name     string
		keyAuths string
		want     []string
	}{
		{
			name:     "current value present",
			keyAuths: `{"id":"ka-1","key":"sk-1"}`,
			want:     nil,
		},
		{
			name:     "old value beside the current one",
			keyAuths: `{"id":"ka-old","key":"sk-old"},{"id":"ka-1","key":"sk-1"}`,
			want:     []string{"DELETE /consumers/consumer-1/key-auth/ka-old"},
		},
		{
			name:     "only the old value",
			keyAuths: `{"id":"ka-old","key":"sk-old"}`,
			want:     []string{"DELETE /consumers/consumer-1/key-auth/ka-old", "POST key-auth sk-1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, writes := keyAuthServer(t, tc.keyAuths)
			defer server.Close()

			client, err := kong.NewClient(pointy.String(server.URL), server.Client())
			require.NoError(t, err)

			s := storagemocks.NewMockStorage(t)
			expectSyncReads(s, nil, `{"allowed_models":[],"denied_models":[],"group_token_pool":false}`)

			err = (&Kong{kongClient: client, storage: s}).SyncAPIKey(groupPolicyKey(nil))

			require.NoError(t, err)
			assert.Equal(t, tc.want, *writes)
		})
	}
}

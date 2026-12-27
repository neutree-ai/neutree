package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/controllers"
	"github.com/neutree-ai/neutree/internal/alert"
	mockgateway "github.com/neutree-ai/neutree/internal/gateway/mocks"
	mockstorage "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

// fakeElector leads only when lead is true, standing in for a replica that
// won or lost the election.
type fakeElector struct{ lead bool }

func (f fakeElector) Run(ctx context.Context, lead func(context.Context)) error {
	if f.lead {
		go lead(ctx)
	}

	<-ctx.Done()

	return nil
}

type startRecorder struct{ started chan struct{} }

func (r *startRecorder) Start(ctx context.Context) {
	close(r.started)
	<-ctx.Done()
}

func (r *startRecorder) Name() string { return "recorder" }

func newLeaderTestApp(t *testing.T, elector fakeElector) (*App, *startRecorder) {
	t.Helper()

	cfg := newTestCoreConfig(t, freePort(t))
	cfg.LeaderElector = elector

	gw := mockgateway.NewMockGateway(t)
	if elector.lead {
		gw.EXPECT().Init().Return(nil).Maybe()
	}

	cfg.Gateway = gw

	rec := &startRecorder{started: make(chan struct{})}

	return NewApp(cfg, map[string]controllers.Controller{"recorder": rec}), rec
}

func TestAppRunStartsBackgroundWorkOnlyOnLeader(t *testing.T) {
	cases := []struct {
		name string
		lead bool
	}{
		{name: "leader", lead: true},
		{name: "standby", lead: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, rec := newLeaderTestApp(t, fakeElector{lead: tc.lead})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- app.Run(ctx) }()

			select {
			case <-rec.started:
				require.True(t, tc.lead, "standby started a controller")
			case <-time.After(500 * time.Millisecond):
				require.False(t, tc.lead, "leader did not start controllers")
			}

			cancel()
			require.NoError(t, <-done)
		})
	}
}

func TestAppRunRetriesGatewayInitWithoutExiting(t *testing.T) {
	gatewayInitBackoffMin = 10 * time.Millisecond
	t.Cleanup(func() { gatewayInitBackoffMin = 2 * time.Second })

	cfg := newTestCoreConfig(t, freePort(t))
	cfg.LeaderElector = fakeElector{lead: true}

	var calls atomic.Int32

	gw := mockgateway.NewMockGateway(t)
	gw.EXPECT().Init().RunAndReturn(func() error {
		if calls.Add(1) < 3 {
			return errors.New("kong down")
		}

		return nil
	}).Maybe()
	cfg.Gateway = gw

	rec := &startRecorder{started: make(chan struct{})}
	app := NewApp(cfg, map[string]controllers.Controller{"recorder": rec})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()

	select {
	case <-rec.started:
	case <-time.After(time.Second):
		t.Fatal("controllers did not start while gateway init was failing")
	}

	require.Eventually(t, func() bool { return calls.Load() >= 3 }, time.Second, 10*time.Millisecond,
		"gateway init was not retried until it succeeded")

	select {
	case err := <-done:
		t.Fatalf("App.Run() returned while gateway init was retrying: %v", err)
	default:
	}

	cancel()
	require.NoError(t, <-done)
}

// evalRecorder is an alert rule that records its first evaluation.
type evalRecorder struct {
	once      sync.Once
	evaluated chan struct{}
}

func (r *evalRecorder) Name() string            { return "recorder" }
func (r *evalRecorder) Interval() time.Duration { return time.Hour }

func (r *evalRecorder) Evaluate(context.Context, func([]alert.Alert)) error {
	r.once.Do(func() { close(r.evaluated) })
	return nil
}

// The gateway check must run while Gateway.Init keeps failing, or a gateway
// that is down as the leader starts never raises GatewayUnreachable.
func TestAppRunEvaluatesAlertRulesWhileGatewayInitFails(t *testing.T) {
	gatewayInitBackoffMin = 10 * time.Millisecond
	t.Cleanup(func() { gatewayInitBackoffMin = 2 * time.Second })

	cfg := newTestCoreConfig(t, freePort(t))
	cfg.LeaderElector = fakeElector{lead: true}

	gw := mockgateway.NewMockGateway(t)
	gw.EXPECT().Init().Return(errors.New("kong down")).Maybe()
	cfg.Gateway = gw

	rule := &evalRecorder{evaluated: make(chan struct{})}

	var probesReady <-chan struct{}

	cfg.NewAlertRules = func(ready <-chan struct{}) []alert.Rule {
		probesReady = ready
		return []alert.Rule{rule}
	}

	app := NewApp(cfg, map[string]controllers.Controller{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()

	select {
	case <-rule.evaluated:
	case <-time.After(2 * time.Second):
		t.Error("alert rules did not run while gateway init was failing")
	}

	select {
	case <-probesReady:
		t.Error("endpoint probes were told the gateway is ready while its init fails")
	default:
	}

	cancel()
	require.NoError(t, <-done)
}

// A delivery the shutdown cuts short is recorded before Run returns, so its
// lease does not hold the alert's later events back.
func TestAppRunRecordsACutShortDeliveryBeforeReturning(t *testing.T) {
	webhookHit := make(chan struct{})
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(webhookHit)
		<-r.Context().Done()
	}))
	defer hook.Close()

	claim := `{"notifications": [{"id": 1, "event": "firing", "attempts": 1, "receiver_id": 1, "receiver_name": "r",
		"payload": {"fingerprint": "0123456789abcdef", "labels": {"alertname": "A"}},
		"webhook": {"url": "` + hook.URL + `"}}]}`

	var (
		claimed  atomic.Bool
		recorded = make(chan string, 1)
	)

	store := mockstorage.NewMockStorage(t)
	store.On("CallDatabaseFunction", "claim_alert_notifications", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			body := `{"notifications": []}`
			if claimed.CompareAndSwap(false, true) {
				body = claim
			}

			_ = json.Unmarshal([]byte(body), args.Get(2))
		}).Return(nil).Maybe()
	store.On("CallDatabaseFunction", "complete_alert_notification", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			time.Sleep(100 * time.Millisecond)
			recorded <- args.Get(1).(map[string]interface{})["p_status"].(string)
		}).Return(nil).Maybe()

	cfg := newTestCoreConfig(t, freePort(t))
	cfg.Storage = store
	cfg.AlertOptions.AddressPolicy = &alert.AddressPolicy{Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}

	app := NewApp(cfg, map[string]controllers.Controller{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()

	select {
	case <-webhookHit:
	case <-time.After(10 * time.Second):
		t.Fatal("the delivery did not start")
	}

	cancel()
	require.NoError(t, <-done)

	select {
	case status := <-recorded:
		require.Equal(t, "released", status)
	default:
		t.Fatal("Run returned before the cut-short delivery was recorded")
	}
}

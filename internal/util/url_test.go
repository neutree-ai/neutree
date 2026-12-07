package util

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

func TestResolveExternalAccessUrl(t *testing.T) {
	const namespace = "neutree"
	const externalHost = "lb.example.com"

	newNodePortService := func(name string, ports []corev1.ServicePort) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeNodePort,
				ClusterIP: "10.0.0.10",
				Ports:     ports,
			},
		}
	}

	httpNodePort := []corev1.ServicePort{
		{Name: "http", Port: 80, NodePort: 30981},
	}
	httpAndHTTPSNodePort := []corev1.ServicePort{
		{Name: "http", Port: 80, NodePort: 30981},
		{Name: "https", Port: 443, NodePort: 31143},
	}

	newLoadBalancerService := func(name string, hostname, ip string) *corev1.Service {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeLoadBalancer,
				ClusterIP: "10.0.0.20",
				Ports: []corev1.ServicePort{
					{Name: "http", Port: 80},
				},
			},
		}
		if hostname != "" || ip != "" {
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: hostname, IP: ip}}
		}
		return svc
	}

	newClusterIPService := func(name string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeClusterIP,
				ClusterIP: "10.0.0.30",
				Ports: []corev1.ServicePort{
					{Name: "http", Port: 80},
				},
			},
		}
	}

	tests := []struct {
		name         string
		services     []*corev1.Service
		externalHost string
		accessURL    string
		want         string
		wantErrSub   string
		lookupErr    error
	}{
		{
			name:         "nodeport single port rewrites to external host and nodePort",
			services:     []*corev1.Service{newNodePortService("kong-proxy", httpNodePort)},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy:80",
			want:         "http://lb.example.com:30981",
		},
		{
			name:         "nodeport https maps to the tls port nodePort and keeps scheme",
			services:     []*corev1.Service{newNodePortService("kong-proxy", httpAndHTTPSNodePort)},
			externalHost: externalHost,
			accessURL:    "https://kong-proxy:443",
			want:         "https://lb.example.com:31143",
		},
		{
			name:         "nodeport preserves path and query",
			services:     []*corev1.Service{newNodePortService("vminsert", httpNodePort)},
			externalHost: externalHost,
			accessURL:    "http://vminsert:80/insert/0/prometheus/?extra=1",
			want:         "http://lb.example.com:30981/insert/0/prometheus/?extra=1",
		},
		{
			name:         "nodeport without external host errors",
			services:     []*corev1.Service{newNodePortService("kong-proxy", httpNodePort)},
			externalHost: "",
			accessURL:    "http://kong-proxy:80",
			wantErrSub:   "nodeport external host not set",
		},
		{
			name:         "nodeport URL without port errors",
			services:     []*corev1.Service{newNodePortService("kong-proxy", httpAndHTTPSNodePort)},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy",
			wantErrSub:   "requires an explicit port",
		},
		{
			name:         "nodeport URL port not in service errors",
			services:     []*corev1.Service{newNodePortService("kong-proxy", httpNodePort)},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy:8080",
			wantErrSub:   "no nodePort assigned",
		},
		{
			name:         "nodeport with unassigned nodePort errors",
			services:     []*corev1.Service{newNodePortService("kong-proxy", []corev1.ServicePort{{Name: "http", Port: 80}})},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy:80",
			wantErrSub:   "no nodePort assigned",
		},
		{
			name:         "loadbalancer hostname keeps existing behavior",
			services:     []*corev1.Service{newLoadBalancerService("kong-proxy", "lb.example.org", "")},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy:80",
			want:         "http://lb.example.org:80",
		},
		{
			name:         "loadbalancer without ingress errors",
			services:     []*corev1.Service{newLoadBalancerService("kong-proxy", "", "")},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy:80",
			wantErrSub:   "load balancer ingress not found",
		},
		{
			name:         "clusterip keeps existing behavior",
			services:     []*corev1.Service{newClusterIPService("grafana")},
			externalHost: externalHost,
			accessURL:    "http://grafana:80",
			want:         "http://10.0.0.30:80",
		},
		{
			name:         "clusterip URL without port keeps existing behavior",
			services:     []*corev1.Service{newClusterIPService("grafana")},
			externalHost: externalHost,
			accessURL:    "http://grafana",
			want:         "http://10.0.0.30",
		},
		{
			name:         "loadbalancer ip-only keeps existing behavior",
			services:     []*corev1.Service{newLoadBalancerService("kong-proxy", "", "203.0.113.10")},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy:80",
			want:         "http://203.0.113.10:80",
		},
		{
			name:         "loadbalancer prefers hostname over ip",
			services:     []*corev1.Service{newLoadBalancerService("kong-proxy", "lb.example.org", "203.0.113.10")},
			externalHost: externalHost,
			accessURL:    "http://kong-proxy:80",
			want:         "http://lb.example.org:80",
		},
		{
			name:         "invalid URL errors",
			services:     []*corev1.Service{newNodePortService("kong-proxy", httpNodePort)},
			externalHost: externalHost,
			accessURL:    "http://:badurl",
			wantErrSub:   "invalid port",
		},
		{
			name:         "nodeport with ipv6 external host brackets the host",
			services:     []*corev1.Service{newNodePortService("kong-proxy", httpNodePort)},
			externalHost: "2001:db8::1",
			accessURL:    "http://kong-proxy:80",
			want:         "http://[2001:db8::1]:30981",
		},
		{
			name:      "external URL without a matching service is preserved",
			accessURL: "https://metrics.example.com:8480/insert/0/prometheus/?extra=1",
			want:      "https://metrics.example.com:8480/insert/0/prometheus/?extra=1",
		},
		{
			name: "empty optional URL is preserved",
		},
		{
			name:       "service lookup connection failure errors",
			accessURL:  "http://vminsert:8480/insert/0/prometheus/",
			lookupErr:  errors.New("connect: connection refused"),
			wantErrSub: "failed to get service neutree/vminsert",
		},
		{
			name:       "service lookup timeout errors",
			accessURL:  "http://vminsert:8480/insert/0/prometheus/",
			lookupErr:  apierrors.NewTimeoutError("request timed out", 1),
			wantErrSub: "failed to get service neutree/vminsert",
		},
		{
			name:       "service lookup permission failure errors",
			accessURL:  "http://vminsert:8480/insert/0/prometheus/",
			lookupErr:  apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "vminsert", errors.New("access denied")),
			wantErrSub: "failed to get service neutree/vminsert",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, svc := range tt.services {
				_, err := client.CoreV1().Services(namespace).Create(context.Background(), svc, metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("failed to seed service: %v", err)
				}
			}

			if tt.lookupErr != nil {
				client.PrependReactor("get", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.lookupErr
				})
			}

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			got, err := resolveExternalAccessUrl(ctx, client, namespace, tt.externalHost, tt.accessURL)
			if tt.wantErrSub != "" {
				if err == nil {
					t.Fatalf("resolveExternalAccessUrl(%q) = %q; want error containing %q", tt.accessURL, got, tt.wantErrSub)
				}
				if !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Fatalf("resolveExternalAccessUrl(%q) error = %v; want error containing %q", tt.accessURL, err, tt.wantErrSub)
				}
				if tt.lookupErr != nil && !errors.Is(err, tt.lookupErr) {
					t.Fatalf("resolveExternalAccessUrl(%q) error = %v; want wrapped error %v", tt.accessURL, err, tt.lookupErr)
				}
				if got != "" {
					t.Fatalf("resolveExternalAccessUrl(%q) = %q; want no URL on error", tt.accessURL, got)
				}
				return
			}

			if err != nil {
				t.Fatalf("resolveExternalAccessUrl(%q) unexpected error: %v", tt.accessURL, err)
			}
			if got != tt.want {
				t.Errorf("resolveExternalAccessUrl(%q) = %q; want %q", tt.accessURL, got, tt.want)
			}
		})
	}
}

func TestResolveExternalAccessUrlRecoversAfterServiceLookupFailure(t *testing.T) {
	const namespace = "neutree"
	const serviceName = "vminsert"
	client := fake.NewSimpleClientset(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: namespace},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
		Status: corev1.ServiceStatus{
			LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "203.0.113.10"}}},
		},
	})
	attempts := 0
	client.PrependReactor("get", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts == 1 {
			return true, nil, apierrors.NewServiceUnavailable("API is starting")
		}
		return false, nil, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got, err := resolveExternalAccessUrl(ctx, client, namespace, "", "http://vminsert:8480/insert/0/prometheus/")
	if err != nil {
		t.Fatalf("resolveExternalAccessUrl() error = %v; want recovery after transient failure", err)
	}
	if got != "http://203.0.113.10:8480/insert/0/prometheus/" {
		t.Fatalf("resolveExternalAccessUrl() = %q; want resolved LoadBalancer URL", got)
	}
	if attempts != 2 {
		t.Fatalf("service lookup attempts = %d; want 2", attempts)
	}
}

func TestResolveExternalAccessUrlCancelsServiceRequestAtDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatalf("create Kubernetes client: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	got, err := resolveExternalAccessUrl(ctx, client, "neutree", "", "http://vminsert:8480/insert/0/prometheus/")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("resolveExternalAccessUrl() error = %v; want deadline exceeded", err)
	}
	if got != "" {
		t.Fatalf("resolveExternalAccessUrl() = %q; want no URL on error", got)
	}
}

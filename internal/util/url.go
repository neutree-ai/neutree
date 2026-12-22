package util

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

// GetExternalAccessUrl resolves a Service URL when running inside a Kubernetes cluster.
// Outside a cluster or when no matching Service exists, it returns the original URL.
// Service lookup failures and misconfigured Services return an error.
func GetExternalAccessUrl(accessUrl string) (string, error) {
	restConfig, err := rest.InClusterConfig()
	if err == nil {
		kubeClient, err := kubernetes.NewForConfig(restConfig)
		if err != nil {
			return "", err
		}

		return resolveExternalAccessUrl(context.Background(), kubeClient, os.Getenv("NAMESPACE"), os.Getenv("NODEPORT_EXTERNAL_HOST"), accessUrl)
	}

	return accessUrl, nil
}

// resolveExternalAccessUrl resolves a Service URL to an externally reachable address.
// Only a missing Service allows fallback to the original URL, which may already be external.
// Lookup retries, including in-flight requests, are limited to 30 seconds before startup fails.
func resolveExternalAccessUrl(ctx context.Context, client kubernetes.Interface, namespace, externalHost, accessUrl string) (string, error) {
	if accessUrl == "" {
		return "", nil
	}

	parse, err := url.Parse(accessUrl)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var s *corev1.Service
	var lastErr error

	err = wait.ExponentialBackoffWithContext(ctx, wait.Backoff{Duration: time.Second, Factor: 2, Steps: 6}, func(ctx context.Context) (bool, error) {
		var lookupErr error

		s, lookupErr = client.CoreV1().Services(namespace).Get(ctx, parse.Hostname(), metav1.GetOptions{})
		if lookupErr == nil || apierrors.IsNotFound(lookupErr) || apierrors.IsForbidden(lookupErr) || apierrors.IsUnauthorized(lookupErr) {
			return true, lookupErr
		}

		lastErr = lookupErr

		return false, nil
	})

	if apierrors.IsNotFound(err) {
		klog.V(4).Infof("failed to get service %s from kubernetes cluster: %v, use original access url %s", parse.Hostname(), err, accessUrl)
		return accessUrl, nil
	}

	if err != nil {
		if wait.Interrupted(err) {
			err = errors.Join(err, lastErr)
		}

		return "", fmt.Errorf("failed to get service %s/%s: %w", namespace, parse.Hostname(), err)
	}

	// For NodePort Services the externally reachable address is the configured external host
	// plus the NodePort paired with the URL's service port; the service port itself (e.g. 80)
	// is only reachable inside the cluster.
	if s.Spec.Type == corev1.ServiceTypeNodePort {
		port := parse.Port()
		if port == "" {
			return "", fmt.Errorf("nodeport service %s requires an explicit port in the URL", s.Name)
		}

		if externalHost == "" {
			return "", errors.New("nodeport external host not set, set the NODEPORT_EXTERNAL_HOST environment variable")
		}

		urlPort, err := strconv.ParseInt(port, 10, 32)
		if err != nil {
			return "", fmt.Errorf("invalid port %q in URL for nodeport service %s", port, s.Name)
		}

		var nodePort int32

		for _, p := range s.Spec.Ports {
			if int64(p.Port) == urlPort {
				nodePort = p.NodePort
				break
			}
		}

		if nodePort == 0 {
			return "", fmt.Errorf("no nodePort assigned for service %s port %s", s.Name, port)
		}

		parse.Host = net.JoinHostPort(externalHost, strconv.Itoa(int(nodePort)))

		return parse.String(), nil
	}

	var externalIP string
	// todo: current only support http, need to support https in the future
	if s.Spec.Type == corev1.ServiceTypeLoadBalancer {
		if len(s.Status.LoadBalancer.Ingress) == 0 {
			return "", errors.New("load balancer ingress not found")
		}

		switch {
		case s.Status.LoadBalancer.Ingress[0].Hostname != "":
			externalIP = s.Status.LoadBalancer.Ingress[0].Hostname
		case s.Status.LoadBalancer.Ingress[0].IP != "":
			externalIP = s.Status.LoadBalancer.Ingress[0].IP
		default:
			return "", errors.New("load balancer ingress hostname/ip not found")
		}
	} else {
		externalIP = s.Spec.ClusterIP
	}

	port := parse.Port()
	if port == "" {
		parse.Host = externalIP
	} else {
		parse.Host = fmt.Sprintf("%s:%s", externalIP, port)
	}

	return parse.String(), nil
}

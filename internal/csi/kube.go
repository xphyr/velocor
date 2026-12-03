package csi

// A minimal Kubernetes API client for the few calls the driver makes itself (CDI storage
// profiles, node identities, warning events); the sidecars do the rest. Plain REST with the
// pod's service account, so the driver doesn't depend on client-go.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

type kubeClient struct {
	base string
	// token is used as is; tokenFile, when set, is read for every request instead: the
	// kubelet rotates projected service account tokens, and the controller and node plugin run
	// for longer than one lives.
	token, tokenFile string
	http             *http.Client
}

func inClusterClient() (*kubeClient, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("not running in a Kubernetes pod (KUBERNETES_SERVICE_HOST/PORT unset)")
	}
	tokenFile := serviceAccountDir + "/token"
	if _, err := os.Stat(tokenFile); err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("service account ca.crt holds no certificate")
	}
	return &kubeClient{
		base:      "https://" + net.JoinHostPort(host, port),
		tokenFile: tokenFile,
		http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

func (k *kubeClient) bearer() (string, error) {
	if k.tokenFile == "" {
		return k.token, nil
	}
	b, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(b)), nil
}

// do sends a request and returns the status code. 404 isn't an error (callers check the code);
// other codes from 300 up are, with the start of the response body.
func (k *kubeClient) do(ctx context.Context, method, path, contentType string, body []byte) (int, error) {
	return k.doJSON(ctx, method, path, contentType, body, nil)
}

// doJSON is do, decoding a successful response into out (when out isn't nil).
func (k *kubeClient) doJSON(ctx context.Context, method, path, contentType string, body []byte, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, k.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	tok, err := k.bearer()
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return resp.StatusCode, nil
	}
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.StatusCode, fmt.Errorf("%s", bytes.TrimSpace(msg))
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// objectMeta is the part of an object's metadata the driver reads and writes.
type objectMeta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace,omitempty"`
	UID             string            `json:"uid,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	OwnerReferences []ownerReference  `json:"ownerReferences,omitempty"`
}

type ownerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
}

type configMap struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   objectMeta        `json:"metadata"`
	Data       map[string]string `json:"data"`
}

// kubeName makes name usable as an object name (a DNS subdomain: 253 characters, lower case).
// A name cut short gets a hash of the whole, so two long names can't end up the same.
func kubeName(prefix, name string) string {
	s := strings.Trim(prefix+sanitizeName(name), "-.")
	if len(s) > 253 {
		sum := sha256.Sum256([]byte(name))
		s = strings.Trim(s[:243], "-.") + "-" + hex.EncodeToString(sum[:4])
	}
	return s
}

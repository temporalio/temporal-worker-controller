// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package clientpool

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type ClientPoolKey struct {
	HostPort            string
	TLSServerName       string
	Namespace           string            // Temporal namespace
	K8sNamespace        string            // Kubernetes namespace to avoid sharing client across namespaces
	SecretName          string            // invalidate cache when the secret name changes
	TLSCACertSecretName string            // invalidate cache when TLS.CACertSecretRef changes
	AuthMode            v1alpha1.AuthMode // invalidate cache when the auth mode changes
	// ServiceAccountTokenAudience invalidates the cache when the Connection
	// audience changes. Service account auth does not use SecretName.
	ServiceAccountTokenAudience string
}

// DefaultServiceAccountTokenPath is the projected token kubelet mounts on every pod.
// Point ServiceAccountTokenPath at a token projected with the Temporal audience when
// the default token's audience is not accepted by the server.
const DefaultServiceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// serviceAccountTokenRefreshFraction is how far through a token's lifetime the
// pool waits before asking a ServiceAccountTokenSource for a replacement.
const serviceAccountTokenRefreshFraction = 0.8

// ServiceAccountTokenSource returns a bearer token for the audience on
// Connection.spec.serviceAccountToken. The pool caches one token per audience.
type ServiceAccountTokenSource func(ctx context.Context, audience string) (string, error)

// CachedClient is a Temporal SDK client paired with a validity check. The pool calls IsValid on every
// cache hit; a false result triggers eviction and re-dial. It is not called at creation time —
// creation success is the error return of CreateClientFunc.
type CachedClient struct {
	Client  sdkclient.Client
	IsValid func() bool
}

// clientAuth carries parsed auth material for the default creation path. It is not cached; the expiry
// is captured in the CachedClient.IsValid closure instead.
type clientAuth struct {
	mode        v1alpha1.AuthMode
	tls         *tls.Config
	credentials sdkclient.Credentials // non-nil only for API key auth
	expiryTime  time.Time             // mTLS only: NotAfter minus safety buffer
}

// CreateClientFunc creates a Temporal SDK client for a connection spec: secret parsing, options, dialing,
// and health check. The pool caches the returned CachedClient.
type CreateClientFunc func(
	ctx context.Context,
	spec v1alpha1.ConnectionSpec,
	temporalNamespace, k8sNamespace, identity string,
) (CachedClient, error)

type ClientPool struct {
	mux       sync.RWMutex
	logger    log.Logger
	clients   map[ClientPoolKey]CachedClient
	k8sClient runtimeclient.Client
	dialFn    func(sdkclient.Options) (sdkclient.Client, error) // sdkclient.Dial in production; stubbable in tests

	// CustomizeClientOptions mutates SDK options before dialing. Consumed by
	// DefaultCreateClient; a wrapper using a custom CreateClientFn owns
	// construction entirely and does not use this hook.
	CustomizeClientOptions func(sdkclient.Options) sdkclient.Options

	// CreateClientFn creates and health-checks a client. Defaults to
	// DefaultCreateClient; a wrapper overrides it to own construction.
	CreateClientFn CreateClientFunc

	// ServiceAccountTokenPath is the shared token file for endpoints without
	// a configured token file. Unused when ServiceAccountTokenSource is set.
	ServiceAccountTokenPath string

	// ServiceAccountTokenPathsByHost maps exact spec.hostPort values to token files.
	// Unused when ServiceAccountTokenSource is set.
	ServiceAccountTokenPathsByHost map[string]string

	// ServiceAccountTokenSource, when set, supplies tokens by Connection audience
	// instead of reading token files.
	ServiceAccountTokenSource ServiceAccountTokenSource

	tokenCacheMux sync.Mutex
	tokenCache    map[string]cachedServiceAccountToken
}

type cachedServiceAccountToken struct {
	token     string
	refreshAt time.Time
	expiresAt time.Time
}

type AuthConfigError struct{ Err error }

func (e *AuthConfigError) Error() string { return e.Err.Error() }
func (e *AuthConfigError) Unwrap() error { return e.Err }

type DialError struct{ Err error }

func (e *DialError) Error() string { return e.Err.Error() }
func (e *DialError) Unwrap() error { return e.Err }

func New(l log.Logger, c runtimeclient.Client, customizeOptions func(sdkclient.Options) sdkclient.Options) *ClientPool {
	cp := &ClientPool{
		logger:                 l,
		clients:                make(map[ClientPoolKey]CachedClient),
		k8sClient:              c,
		dialFn:                 sdkclient.Dial,
		CustomizeClientOptions: customizeOptions,
	}
	cp.CreateClientFn = cp.DefaultCreateClient
	return cp
}

// EvictClient removes and closes the client for key. No-op if absent.
func (cp *ClientPool) EvictClient(key ClientPoolKey) {
	cp.mux.Lock()
	defer cp.mux.Unlock()
	if cc, ok := cp.clients[key]; ok {
		cc.Client.Close()
		delete(cp.clients, key)
	}
}

// GetClient returns a cached or newly created Temporal client for the connection spec. The pool
// caches the result; on a cache hit, IsValid decides whether the cached client is still usable.
func (cp *ClientPool) GetClient(
	ctx context.Context,
	spec v1alpha1.ConnectionSpec,
	temporalNamespace, k8sNamespace, identity string,
) (sdkclient.Client, ClientPoolKey, error) {
	if err := spec.Validate(); err != nil {
		return nil, ClientPoolKey{}, &AuthConfigError{Err: err}
	}
	key := cp.createKey(spec, temporalNamespace, k8sNamespace)
	if cc, ok := cp.getClientByKey(key); ok && cc.IsValid() {
		return cc.Client, key, nil
	}
	cc, err := cp.CreateClientFn(ctx, spec, temporalNamespace, k8sNamespace, identity)
	if err != nil {
		return nil, ClientPoolKey{}, err
	}
	cp.cacheClient(key, cc)
	return cc.Client, key, nil
}

// DefaultCreateClient is the built-in creation path: parse the referenced Secret, build SDK
// options, dial, health-check, and return a CachedClient whose IsValid checks mTLS
// cert expiry. It reads CustomizeClientOptions from the pool struct; a wrapper
// using a custom CreateClientFn owns construction entirely.
func (cp *ClientPool) DefaultCreateClient(
	ctx context.Context,
	spec v1alpha1.ConnectionSpec,
	temporalNamespace, k8sNamespace, identity string,
) (CachedClient, error) {
	auth, err := cp.parseClientSecret(ctx, spec, k8sNamespace)
	if err != nil {
		return CachedClient{}, &AuthConfigError{Err: err}
	}
	clientOpts := cp.getClientOptions(spec, temporalNamespace, identity, auth)
	if cp.CustomizeClientOptions != nil {
		clientOpts = cp.CustomizeClientOptions(clientOpts)
	}
	client, err := cp.dialFn(clientOpts)
	if err != nil {
		return CachedClient{}, &DialError{Err: err}
	}
	if err := cp.healthCheck(client, auth); err != nil {
		client.Close()
		return CachedClient{}, &DialError{Err: err}
	}
	return CachedClient{
		Client:  client,
		IsValid: cp.defaultValidityCheck(auth),
	}, nil
}

// defaultValidityCheck returns the IsValid closure for a cached client. For mTLS it checks cert expiry on
// every call; otherwise the client is always considered valid.
func (cp *ClientPool) defaultValidityCheck(auth clientAuth) func() bool {
	if auth.mode != v1alpha1.AuthModeTLS {
		return func() bool { return true }
	}
	return func() bool {
		expired := isCertificateExpired(auth.expiryTime)
		if expired {
			cp.logger.Warn("Certificate is expired or is going to expire soon")
			return false
		}
		return true
	}
}

func (cp *ClientPool) createKey(spec v1alpha1.ConnectionSpec, temporalNamespace string, k8sNamespace string) ClientPoolKey {
	audience := ""
	if spec.AuthMode() == v1alpha1.AuthModeServiceAccountToken && spec.ServiceAccountToken != nil {
		audience = spec.ServiceAccountToken.Audience
	}
	return ClientPoolKey{
		HostPort:                    spec.HostPort,
		TLSServerName:               spec.TLSServerName(),
		Namespace:                   temporalNamespace,
		K8sNamespace:                k8sNamespace,
		SecretName:                  spec.SecretName(),
		TLSCACertSecretName:         spec.TLSCACertSecretName(),
		AuthMode:                    spec.AuthMode(),
		ServiceAccountTokenAudience: audience,
	}
}

func (cp *ClientPool) getClientByKey(key ClientPoolKey) (CachedClient, bool) {
	cp.mux.RLock()
	defer cp.mux.RUnlock()
	cc, ok := cp.clients[key]
	if !ok {
		return CachedClient{}, false
	}
	return cc, true
}

// Clients returns a snapshot of the cached clients.
func (cp *ClientPool) Clients() map[ClientPoolKey]sdkclient.Client {
	cp.mux.RLock()
	defer cp.mux.RUnlock()
	out := make(map[ClientPoolKey]sdkclient.Client, len(cp.clients))
	for k, cc := range cp.clients {
		out[k] = cc.Client
	}
	return out
}

type namespaceHeadersProvider string

func (p namespaceHeadersProvider) GetHeaders(context.Context) (map[string]string, error) {
	return map[string]string{"temporal-namespace": string(p)}, nil
}

func (cp *ClientPool) getClientOptions(spec v1alpha1.ConnectionSpec, temporalNamespace, identity string, auth clientAuth) sdkclient.Options {
	opts := sdkclient.Options{
		Logger:          cp.logger,
		HostPort:        spec.HostPort,
		Namespace:       temporalNamespace,
		Identity:        identity,
		HeadersProvider: namespaceHeadersProvider(temporalNamespace),
	}
	opts.ConnectionOptions.TLS = auth.tls
	if auth.credentials != nil {
		opts.Credentials = auth.credentials
	}
	return opts
}

func (cp *ClientPool) fetchClientUsingMTLSSecret(secret corev1.Secret, spec v1alpha1.ConnectionSpec) (clientAuth, error) {
	tlsServerName := spec.TLSServerName()

	pemCert := secret.Data["tls.crt"]
	exp, err := calculateCertificateExpirationTime(pemCert, 5*time.Minute)
	if err != nil {
		return clientAuth{}, errors.New("failed to check certificate expiration: " + err.Error())
	}
	expired := isCertificateExpired(exp)
	if expired {
		return clientAuth{}, errors.New("certificate is expired or is going to expire soon")
	}

	cert, err := tls.X509KeyPair(secret.Data["tls.crt"], secret.Data["tls.key"])
	if err != nil {
		return clientAuth{}, err
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ServerName:   tlsServerName,
	}
	// Append the secret's CA to the system pool so privately-signed servers are trusted alongside public
	// CAs. When ca.crt is absent, RootCAs stays unset and Go uses the system pool.
	if caCert, ok := secret.Data["ca.crt"]; ok && len(caCert) > 0 {
		rootCAs, err := cp.TLSCertPool(caCert)
		if err != nil {
			return clientAuth{}, err
		}
		tlsCfg.RootCAs = rootCAs
	}

	return clientAuth{
		mode:       v1alpha1.AuthModeTLS,
		tls:        tlsCfg,
		expiryTime: exp,
	}, nil
}

func (cp *ClientPool) fetchClientUsingAPIKeySecret(spec v1alpha1.ConnectionSpec, k8sNamespace string, caCert []byte) (clientAuth, error) {
	tlsServerName := spec.TLSServerName()
	tlsCfg := &tls.Config{ServerName: tlsServerName}
	rootCAs, err := cp.TLSCertPool(caCert)
	if err != nil {
		return clientAuth{}, err
	}
	tlsCfg.RootCAs = rootCAs

	secretName := spec.APIKeySecretRef.Name
	secretKey := spec.APIKeySecretRef.Key
	credentials := sdkclient.NewAPIKeyDynamicCredentials(func(ctx context.Context) (string, error) {
		return cp.fetchAPIKeyFromSecret(ctx, secretName, k8sNamespace, secretKey)
	})

	return clientAuth{
		mode:        v1alpha1.AuthModeAPIKey,
		tls:         tlsCfg,
		credentials: credentials,
	}, nil
}

func (cp *ClientPool) serviceAccountTokenPath(hostPort string) (string, error) {
	if path, ok := cp.ServiceAccountTokenPathsByHost[hostPort]; ok {
		return path, nil
	}
	if cp.ServiceAccountTokenPath != "" {
		return cp.ServiceAccountTokenPath, nil
	}
	if len(cp.ServiceAccountTokenPathsByHost) > 0 {
		return "", fmt.Errorf("no service account token file configured for Temporal endpoint %q", hostPort)
	}
	return DefaultServiceAccountTokenPath, nil
}

func readServiceAccountToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read service account token file %q: %w", path, err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", fmt.Errorf("service account token file %q is empty", path)
	}
	return token, nil
}

func (cp *ClientPool) fetchClientUsingServiceAccountToken(ctx context.Context, spec v1alpha1.ConnectionSpec, caCert []byte) (clientAuth, error) {
	var readToken func(context.Context) (string, error)
	if cp.ServiceAccountTokenSource != nil {
		audience := ""
		if spec.ServiceAccountToken != nil {
			audience = spec.ServiceAccountToken.Audience
		}
		// Fail at creation when the source cannot provide a token. Later RPCs use the cache.
		if _, err := cp.tokenFromSource(ctx, audience); err != nil {
			return clientAuth{}, err
		}
		readToken = func(ctx context.Context) (string, error) {
			return cp.tokenFromSource(ctx, audience)
		}
	} else {
		path, err := cp.serviceAccountTokenPath(spec.HostPort)
		if err != nil {
			return clientAuth{}, err
		}
		// Fail at creation when the file is missing. The callback reads it again per RPC.
		if _, err := readServiceAccountToken(path); err != nil {
			return clientAuth{}, err
		}
		readToken = func(context.Context) (string, error) {
			return readServiceAccountToken(path)
		}
	}

	// The token is sent as a bearer credential. The SDK enables TLS for that
	// credential, and ServerName plus an optional private CA are applied the
	// same way as API key auth so the controller can verify the frontend.
	tlsServerName := spec.TLSServerName()
	tlsCfg := &tls.Config{ServerName: tlsServerName}
	rootCAs, err := cp.TLSCertPool(caCert)
	if err != nil {
		return clientAuth{}, err
	}
	tlsCfg.RootCAs = rootCAs

	credentials := sdkclient.NewAPIKeyDynamicCredentials(readToken)
	return clientAuth{
		mode:        v1alpha1.AuthModeServiceAccountToken,
		tls:         tlsCfg,
		credentials: credentials,
	}, nil
}

func (cp *ClientPool) tokenFromSource(ctx context.Context, audience string) (string, error) {
	now := time.Now()
	cp.tokenCacheMux.Lock()
	if ent, ok := cp.tokenCache[audience]; ok && now.Before(ent.refreshAt) {
		token := ent.token
		cp.tokenCacheMux.Unlock()
		return token, nil
	}
	cp.tokenCacheMux.Unlock()

	token, err := cp.ServiceAccountTokenSource(ctx, audience)
	if err == nil {
		token = strings.TrimSpace(token)
		if token == "" {
			err = fmt.Errorf("service account token source returned an empty token for audience %q", audience)
		}
	}
	if err != nil {
		cp.tokenCacheMux.Lock()
		defer cp.tokenCacheMux.Unlock()
		if ent, ok := cp.tokenCache[audience]; ok && time.Now().Before(ent.expiresAt) {
			return ent.token, nil
		}
		return "", err
	}
	cp.tokenCacheMux.Lock()
	defer cp.tokenCacheMux.Unlock()
	if cp.tokenCache == nil {
		cp.tokenCache = map[string]cachedServiceAccountToken{}
	}
	// Another caller may have refreshed this audience while the source ran.
	if ent, ok := cp.tokenCache[audience]; ok && now.Before(ent.refreshAt) {
		return ent.token, nil
	}
	refreshAt, expiresAt := serviceAccountTokenLifetime(token, now)
	cp.tokenCache[audience] = cachedServiceAccountToken{
		token:     token,
		refreshAt: refreshAt,
		expiresAt: expiresAt,
	}
	return token, nil
}

// serviceAccountTokenLifetime is when to refresh (80% of the way from iat to exp)
// and when the token expires. Tokens without those claims are not reused.
func serviceAccountTokenLifetime(token string, now time.Time) (refreshAt, expiresAt time.Time) {
	iat, exp, ok := jwtIssuedAndExpiry(token)
	if !ok {
		return now, now
	}
	expiresAt = time.Unix(exp, 0)
	start := now
	if iat > 0 {
		start = time.Unix(iat, 0)
	}
	if !expiresAt.After(start) {
		return now, expiresAt
	}
	lifetime := expiresAt.Sub(start)
	refreshAt = start.Add(time.Duration(float64(lifetime) * serviceAccountTokenRefreshFraction))
	return refreshAt, expiresAt
}

func jwtIssuedAndExpiry(token string) (iat, exp int64, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return 0, 0, false
		}
	}
	var claims struct {
		IssuedAt int64 `json:"iat"`
		Expiry   int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Expiry <= 0 {
		return 0, 0, false
	}
	return claims.IssuedAt, claims.Expiry, true
}

func (cp *ClientPool) fetchClientUsingNoCredentials(spec v1alpha1.ConnectionSpec, caCert []byte) (clientAuth, error) {
	tlsServerName := spec.TLSServerName()
	rootCAs, err := cp.TLSCertPool(caCert)
	if err != nil {
		return clientAuth{}, err
	}
	var tlsCfg *tls.Config
	if tlsServerName != "" || rootCAs != nil {
		tlsCfg = &tls.Config{ServerName: tlsServerName, RootCAs: rootCAs}
	}

	return clientAuth{
		mode: v1alpha1.AuthModeNoCredentials,
		tls:  tlsCfg,
	}, nil
}

// TLSCertPool returns the system CA pool with caCert appended. Returns (nil, nil) when caCert
// is empty, leaving RootCAs unset so Go falls back to the system pool.
func (cp *ClientPool) TLSCertPool(caCert []byte) (*x509.CertPool, error) {
	if len(caCert) == 0 {
		return nil, nil
	}
	rootCAs, err := x509.SystemCertPool()
	if err != nil {
		cp.logger.Warn("Failed to load system CA pool, falling back to empty pool", "error", err)
		rootCAs = x509.NewCertPool()
	}
	if !rootCAs.AppendCertsFromPEM(caCert) {
		return nil, errors.New("failed to parse CA certificate from secret")
	}
	return rootCAs, nil
}

// parseClientSecret fetches the referenced Secret, resolves the CA cert, and returns auth material for the
// connection's auth mode.
func (cp *ClientPool) parseClientSecret(
	ctx context.Context,
	spec v1alpha1.ConnectionSpec,
	k8sNamespace string,
) (clientAuth, error) {
	var secret corev1.Secret
	if spec.SecretName() != "" {
		if err := cp.k8sClient.Get(ctx, types.NamespacedName{
			Name:      spec.SecretName(),
			Namespace: k8sNamespace,
		}, &secret); err != nil {
			return clientAuth{}, err
		}
	}

	// TLS.CACertSecretRef applies to API_KEY, SERVICE_ACCOUNT_TOKEN, and NO_CREDENTIALS.
	// AuthModeTLS ignores it (its own ca.crt covers it), and the two are mutually exclusive by CEL validation.
	var caCert []byte
	if caCertSecretName := spec.TLSCACertSecretName(); caCertSecretName != "" {
		var caSecret corev1.Secret
		if err := cp.k8sClient.Get(ctx, types.NamespacedName{
			Name:      caCertSecretName,
			Namespace: k8sNamespace,
		}, &caSecret); err != nil {
			return clientAuth{}, fmt.Errorf("failed to read CA secret %q: %w", caCertSecretName, err)
		}
		// This field's only purpose is carrying a CA, so a missing ca.crt key is a misconfiguration, not
		// "no CA requested".
		var ok bool
		caCert, ok = caSecret.Data["ca.crt"]
		if !ok || len(caCert) == 0 {
			return clientAuth{}, fmt.Errorf("CA secret %q referenced by tls.caCertSecretRef has no ca.crt key", caCertSecretName)
		}
	}

	switch spec.AuthMode() {
	case v1alpha1.AuthModeTLS:
		if secret.Type != corev1.SecretTypeTLS && secret.Type != corev1.SecretTypeOpaque {
			return clientAuth{}, fmt.Errorf("secret %s must be of type kubernetes.io/tls or Opaque", secret.Name)
		}
		return cp.fetchClientUsingMTLSSecret(secret, spec)

	case v1alpha1.AuthModeAPIKey:
		if secret.Type != corev1.SecretTypeOpaque {
			return clientAuth{}, fmt.Errorf("secret %s must be of type kubernetes.io/opaque", secret.Name)
		}
		return cp.fetchClientUsingAPIKeySecret(spec, k8sNamespace, caCert)

	case v1alpha1.AuthModeServiceAccountToken:
		return cp.fetchClientUsingServiceAccountToken(ctx, spec, caCert)

	case v1alpha1.AuthModeNoCredentials:
		return cp.fetchClientUsingNoCredentials(spec, caCert)

	default:
		return clientAuth{}, fmt.Errorf("invalid auth mode: %s", spec.AuthMode())
	}
}

// healthCheck probes the client for readiness. Skipped for bearer-token auth (API keys and
// service account tokens may be namespace-scoped and can't call this system-level RPC);
// safe because client.Dial already calls GetSystemInfo, a superset of CheckHealth.
func (cp *ClientPool) healthCheck(c sdkclient.Client, auth clientAuth) error {
	if auth.mode == v1alpha1.AuthModeAPIKey || auth.mode == v1alpha1.AuthModeServiceAccountToken {
		return nil
	}
	if _, err := c.CheckHealth(context.Background(), &sdkclient.CheckHealthRequest{}); err != nil {
		return fmt.Errorf("temporal server health check failed: %w", err)
	}
	return nil
}

func (cp *ClientPool) cacheClient(key ClientPoolKey, cc CachedClient) {
	cp.mux.Lock()
	defer cp.mux.Unlock()
	cp.clients[key] = cc
}

// SetClientForTesting caches a stub client, bypassing the dial. Test-only.
func (cp *ClientPool) SetClientForTesting(key ClientPoolKey, c sdkclient.Client) {
	cp.cacheClient(key, CachedClient{Client: c, IsValid: func() bool { return true }})
}

func (cp *ClientPool) Close() {
	cp.mux.Lock()
	defer cp.mux.Unlock()

	for _, cc := range cp.clients {
		cc.Client.Close()
	}

	cp.clients = make(map[ClientPoolKey]CachedClient)
}

func (cp *ClientPool) fetchAPIKeyFromSecret(ctx context.Context, secretName, k8sNamespace, secretKey string) (string, error) {
	var s corev1.Secret
	if err := cp.k8sClient.Get(ctx, types.NamespacedName{Name: secretName, Namespace: k8sNamespace}, &s); err != nil {
		return "", fmt.Errorf("failed to read API key secret %s/%s: %w", k8sNamespace, secretName, err)
	}
	return string(s.Data[secretKey]), nil
}

func calculateCertificateExpirationTime(certBytes []byte, bufferTime time.Duration) (time.Time, error) {
	if len(certBytes) == 0 {
		return time.Time{}, errors.New("no certificate bytes provided")
	}

	block, _ := pem.Decode(certBytes)
	if block == nil {
		return time.Time{}, errors.New("failed to decode PEM block")
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse certificate: %v", err)
	}

	return cert.NotAfter.Add(-bufferTime), nil
}

func isCertificateExpired(expiryTime time.Time) bool {
	return time.Now().After(expiryTime)
}

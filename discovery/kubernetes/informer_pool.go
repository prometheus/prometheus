// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/config"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/prometheus/prometheus/discovery"
)

// DiscoveryOption configures optional Discovery behavior.
type DiscoveryOption func(*Discovery)

// WithInformerPool configures Discovery to share Kubernetes informers through pool.
// When pool is nil, Discovery creates dedicated informers as usual.
func WithInformerPool(pool *InformerPool) DiscoveryOption {
	return func(d *Discovery) {
		d.pool = pool
	}
}

type informerPoolContextKey struct{}

// ContextWithInformerPool returns a copy of ctx carrying pool for use with
// discovery.DiscovererOptions.Context (or discovery.WithDiscovererContext).
func ContextWithInformerPool(ctx context.Context, pool *InformerPool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if pool == nil {
		return ctx
	}
	return context.WithValue(ctx, informerPoolContextKey{}, pool)
}

func informerPoolFromContext(ctx context.Context) *InformerPool {
	if ctx == nil {
		return nil
	}
	if pool, ok := ctx.Value(informerPoolContextKey{}).(*InformerPool); ok && pool != nil {
		return pool
	}
	if state := discovery.SharedStateFromContext(ctx); state != nil {
		return state.GetOrCreate(informerPoolContextKey{}, func() any {
			return NewInformerPool()
		}).(*InformerPool)
	}
	return nil
}

// InformerPool shares equivalent Kubernetes informers across Discovery instances.
// An InformerPool is safe for concurrent use by multiple goroutines.
type InformerPool struct {
	mu      sync.Mutex
	entries map[informerKey]*pooledInformer
}

// NewInformerPool creates a new InformerPool.
func NewInformerPool() *InformerPool {
	return &InformerPool{
		entries: make(map[informerKey]*pooledInformer),
	}
}

type informerKey struct {
	clientKey     string
	resource      string
	namespace     string
	labelSelector string
	fieldSelector string
}

type pooledInformer struct {
	mu                 sync.Mutex
	informer           cache.SharedIndexInformer
	registeredIndexers map[string]struct{}
	cancel             context.CancelFunc
	done               chan struct{}
	refs               int
	failureCounts      map[prometheus.Counter]int
}

func (p *InformerPool) acquire(
	key informerKey,
	lw cache.ListerWatcher,
	exampleObject runtime.Object,
	indexers cache.Indexers,
	failuresCount prometheus.Counter,
) (managedInformer, error) {
	if indexers == nil {
		indexers = make(cache.Indexers)
	}
	if key.clientKey == "" {
		inf := cache.NewSharedIndexInformer(lw, exampleObject, resyncDisabled, indexers)
		if failuresCount != nil {
			if err := inf.SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
				failuresCount.Inc()
				cache.DefaultWatchErrorHandler(ctx, r, err)
			}); err != nil {
				return nil, err
			}
		}
		return newDedicatedManagedInformer(inf), nil
	}

	for {
		p.mu.Lock()
		entry, ok := p.entries[key]
		if ok {
			entry.mu.Lock()
			if !entry.informer.IsStopped() && entry.refs > 0 {
				if err := entry.ensureIndexers(indexers); err != nil {
					entry.mu.Unlock()
					p.mu.Unlock()
					return nil, err
				}
				entry.refs++
				if failuresCount != nil {
					entry.failureCounts[failuresCount]++
				}
				entry.mu.Unlock()
				p.mu.Unlock()
				return newPooledManagedInformer(p, key, entry, failuresCount), nil
			}
			done := entry.done
			entry.mu.Unlock()
			p.mu.Unlock()
			// Wait for a stopping informer with the same key to finish shutting down
			// before creating its replacement.
			<-done
			continue
		}

		inf := cache.NewSharedIndexInformer(lw, exampleObject, resyncDisabled, indexers)
		ctx, cancel := context.WithCancel(context.Background())
		registeredIndexers := make(map[string]struct{}, len(indexers))
		for name := range indexers {
			registeredIndexers[name] = struct{}{}
		}
		entry = &pooledInformer{
			informer:           inf,
			registeredIndexers: registeredIndexers,
			cancel:             cancel,
			done:               make(chan struct{}),
			refs:               1,
			failureCounts:      make(map[prometheus.Counter]int),
		}
		if failuresCount != nil {
			entry.failureCounts[failuresCount] = 1
		}
		if err := inf.SetWatchErrorHandlerWithContext(entry.watchErrorHandler); err != nil {
			cancel()
			p.mu.Unlock()
			return nil, err
		}
		p.entries[key] = entry
		p.mu.Unlock()

		go func() {
			defer close(entry.done)
			inf.RunWithContext(ctx)
		}()

		return newPooledManagedInformer(p, key, entry, failuresCount), nil
	}
}

func (e *pooledInformer) watchErrorHandler(ctx context.Context, r *cache.Reflector, err error) {
	e.mu.Lock()
	counters := make([]prometheus.Counter, 0, len(e.failureCounts))
	for c := range e.failureCounts {
		counters = append(counters, c)
	}
	e.mu.Unlock()

	for _, c := range counters {
		c.Inc()
	}
	cache.DefaultWatchErrorHandler(ctx, r, err)
}

func (p *InformerPool) release(key informerKey, entry *pooledInformer, failuresCount prometheus.Counter) {
	var (
		cancel context.CancelFunc
		done   chan struct{}
	)

	p.mu.Lock()
	entry.mu.Lock()
	if failuresCount != nil {
		if n := entry.failureCounts[failuresCount]; n <= 1 {
			delete(entry.failureCounts, failuresCount)
		} else {
			entry.failureCounts[failuresCount] = n - 1
		}
	}
	entry.refs--
	if entry.refs == 0 {
		cancel = entry.cancel
		done = entry.done
	}
	entry.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	p.mu.Unlock()

	if done != nil {
		<-done
		p.mu.Lock()
		if p.entries[key] == entry {
			delete(p.entries, key)
		}
		p.mu.Unlock()
	}
}

func (e *pooledInformer) ensureIndexers(required cache.Indexers) error {
	if len(required) == 0 {
		return nil
	}
	var missing cache.Indexers
	for name, fn := range required {
		if _, ok := e.registeredIndexers[name]; ok {
			continue
		}
		if missing == nil {
			missing = make(cache.Indexers)
		}
		missing[name] = fn
	}
	if len(missing) == 0 {
		return nil
	}
	if err := e.informer.AddIndexers(missing); err != nil {
		return err
	}
	for name := range missing {
		e.registeredIndexers[name] = struct{}{}
	}
	return nil
}

// managedInformer wraps a cache.SharedIndexInformer so that event handler
// registrations are tracked per consumer: HasSynced waits for all registered
// handlers (important when joining an already-running shared informer), and
// Run removes those handlers and releases the pool reference on shutdown.
type managedInformer interface {
	cache.SharedIndexInformer
}

type consumerInformer struct {
	cache.SharedIndexInformer

	mu      sync.Mutex
	handles []cache.ResourceEventHandlerRegistration

	dedicated bool

	releaseOnce sync.Once
	onRelease   func()
}

func newDedicatedManagedInformer(inf cache.SharedIndexInformer) managedInformer {
	return &consumerInformer{
		SharedIndexInformer: inf,
		dedicated:           true,
	}
}

func newPooledManagedInformer(pool *InformerPool, key informerKey, entry *pooledInformer, failuresCount prometheus.Counter) managedInformer {
	return &consumerInformer{
		SharedIndexInformer: entry.informer,
		onRelease: func() {
			pool.release(key, entry, failuresCount)
		},
	}
}

func (c *consumerInformer) recordHandle(h cache.ResourceEventHandlerRegistration, err error) (cache.ResourceEventHandlerRegistration, error) {
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.handles = append(c.handles, h)
	c.mu.Unlock()
	return h, nil
}

func (c *consumerInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return c.recordHandle(c.SharedIndexInformer.AddEventHandler(handler))
}

func (c *consumerInformer) AddEventHandlerWithResyncPeriod(handler cache.ResourceEventHandler, resyncPeriod time.Duration) (cache.ResourceEventHandlerRegistration, error) {
	return c.recordHandle(c.SharedIndexInformer.AddEventHandlerWithResyncPeriod(handler, resyncPeriod))
}

func (c *consumerInformer) AddEventHandlerWithOptions(handler cache.ResourceEventHandler, options cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	return c.recordHandle(c.SharedIndexInformer.AddEventHandlerWithOptions(handler, options))
}

func (c *consumerInformer) HasSynced() bool {
	if !c.SharedIndexInformer.HasSynced() {
		return false
	}
	c.mu.Lock()
	handles := slicesClone(c.handles)
	c.mu.Unlock()

	for _, h := range handles {
		if !h.HasSynced() {
			return false
		}
	}
	return true
}

func (c *consumerInformer) Run(stopCh <-chan struct{}) {
	if c.dedicated {
		c.SharedIndexInformer.Run(stopCh)
		return
	}
	<-stopCh
	c.cleanup()
}

func (c *consumerInformer) RunWithContext(ctx context.Context) {
	if c.dedicated {
		c.SharedIndexInformer.RunWithContext(ctx)
		return
	}
	<-ctx.Done()
	c.cleanup()
}

func (c *consumerInformer) cleanup() {
	c.releaseOnce.Do(func() {
		c.mu.Lock()
		handles := slicesClone(c.handles)
		c.handles = nil
		c.mu.Unlock()

		for _, h := range handles {
			_ = cache.ShutDownEventHandler(c.SharedIndexInformer, h)
		}
		if c.onRelease != nil {
			c.onRelease()
		}
	})
}

func slicesClone[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	out := make([]T, len(s))
	copy(out, s)
	return out
}

func canonicalLabelSelector(raw string) string {
	if raw == "" {
		return ""
	}
	sel, err := labels.Parse(raw)
	if err != nil {
		return raw
	}
	return sel.String()
}

func canonicalFieldSelector(raw string) string {
	if raw == "" {
		return ""
	}
	sel, err := fields.ParseSelector(raw)
	if err != nil {
		return raw
	}
	return sel.String()
}

// buildClientKey computes a deterministic identity string for the Kubernetes
// client configuration used by Discovery. If the configuration includes
// non-comparable hooks or options whose equivalence cannot be proven, it
// returns "" so informers are not shared across potentially distinct clients.
func buildClientKey(conf *SDConfig, kcfg *rest.Config, httpOpts []config.HTTPClientOption) string {
	if len(httpOpts) > 0 {
		// HTTPClientOptions are functional options (DialContext, SecretManager, etc.)
		// whose equality cannot be reliably inspected.
		return ""
	}
	if conf == nil || kcfg == nil {
		return ""
	}

	switch {
	case conf.KubeConfig != "":
		if !isShareableRESTConfig(kcfg) {
			return ""
		}
		return "kubeconfig:" + restConfigFingerprint(kcfg)
	case conf.APIServer.URL == nil:
		if !isShareableRESTConfig(kcfg) {
			return ""
		}
		return "incluster:" + restConfigFingerprint(kcfg)
	default:
		b, err := httpClientConfigFingerprint(conf.HTTPClientConfig)
		if err != nil {
			return ""
		}
		return "apiserver:" + conf.APIServer.String() + "|" + b
	}
}

func isShareableRESTConfig(kcfg *rest.Config) bool {
	return kcfg.Transport == nil &&
		kcfg.WrapTransport == nil &&
		kcfg.RateLimiter == nil &&
		kcfg.Dial == nil &&
		kcfg.Proxy == nil &&
		kcfg.AuthConfigPersister == nil
}

type restConfigKeyData struct {
	Host                string
	APIPath             string
	AcceptContentTypes  string
	ContentType         string
	Username            string
	Password            string
	BearerToken         string
	BearerTokenFile     string
	ImpersonateUserName string
	ImpersonateUID      string
	ImpersonateGroups   []string
	ImpersonateExtra    map[string][]string
	AuthProviderName    string
	AuthProviderConfig  map[string]string
	ExecCommand         string
	ExecArgs            []string
	ExecEnv             []string
	ExecAPIVersion      string
	ExecInstallHint     string
	ExecProvideCluster  bool
	ExecInteractiveMode string
	TLSInsecure         bool
	TLSServerName       string
	TLSCertFile         string
	TLSKeyFile          string
	TLSCAFile           string
	TLSCertData         []byte
	TLSKeyData          []byte
	TLSCAData           []byte
	TLSNextProtos       []string
	UserAgent           string
	DisableCompression  bool
	QPS                 float32
	Burst               int
	Timeout             int64
}

func restConfigFingerprint(kcfg *rest.Config) string {
	data := restConfigKeyData{
		Host:                kcfg.Host,
		APIPath:             kcfg.APIPath,
		AcceptContentTypes:  kcfg.AcceptContentTypes,
		ContentType:         kcfg.ContentType,
		Username:            kcfg.Username,
		Password:            kcfg.Password,
		BearerToken:         kcfg.BearerToken,
		BearerTokenFile:     cleanFile(kcfg.BearerTokenFile),
		ImpersonateUserName: kcfg.Impersonate.UserName,
		ImpersonateUID:      kcfg.Impersonate.UID,
		ImpersonateGroups:   slicesClone(kcfg.Impersonate.Groups),
		ImpersonateExtra:    cloneStringSliceMap(kcfg.Impersonate.Extra),
		TLSInsecure:         kcfg.Insecure,
		TLSServerName:       kcfg.ServerName,
		TLSCertFile:         cleanFile(kcfg.CertFile),
		TLSKeyFile:          cleanFile(kcfg.KeyFile),
		TLSCAFile:           cleanFile(kcfg.CAFile),
		TLSCertData:         kcfg.CertData,
		TLSKeyData:          kcfg.KeyData,
		TLSCAData:           kcfg.CAData,
		TLSNextProtos:       slicesClone(kcfg.NextProtos),
		UserAgent:           kcfg.UserAgent,
		DisableCompression:  kcfg.DisableCompression,
		QPS:                 kcfg.QPS,
		Burst:               kcfg.Burst,
		Timeout:             int64(kcfg.Timeout),
	}
	if kcfg.AuthProvider != nil {
		data.AuthProviderName = kcfg.AuthProvider.Name
		data.AuthProviderConfig = maps.Clone(kcfg.AuthProvider.Config)
	}
	if kcfg.ExecProvider != nil {
		if kcfg.ExecProvider.Config != nil {
			// Arbitrary runtime.Object extension in ExecProvider; avoid guessing equality.
			return ""
		}
		data.ExecCommand = kcfg.ExecProvider.Command
		data.ExecArgs = slicesClone(kcfg.ExecProvider.Args)
		for _, env := range kcfg.ExecProvider.Env {
			data.ExecEnv = append(data.ExecEnv, env.Name+"="+env.Value)
		}
		data.ExecAPIVersion = kcfg.ExecProvider.APIVersion
		data.ExecInstallHint = kcfg.ExecProvider.InstallHint
		data.ExecProvideCluster = kcfg.ExecProvider.ProvideClusterInfo
		data.ExecInteractiveMode = string(kcfg.ExecProvider.InteractiveMode)
	}
	b, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	return string(b)
}

func cloneStringSliceMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = slicesClone(v)
	}
	return out
}

func cleanFile(p string) string {
	if p == "" {
		return ""
	}
	if info, err := os.Stat(p); err == nil {
		return fmt.Sprintf("%s:%d:%d", p, info.Size(), info.ModTime().UnixNano())
	}
	return p
}

// httpClientConfigFingerprint serializes HTTPClientConfig including inline secret
// values (unlike yaml/json marshaling on config.Secret which redacts secrets).
func httpClientConfigFingerprint(cfg config.HTTPClientConfig) (string, error) {
	// Reject unexported proxyFunc or custom state we can't inspect if ProxyConfig has non-zero unexported fields.
	var sb strings.Builder
	write := func(k, v string) {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(v)
		sb.WriteByte(';')
	}

	write("follow_redirects", strconv.FormatBool(cfg.FollowRedirects))
	write("enable_http2", strconv.FormatBool(cfg.EnableHTTP2))
	write("bearer_token", string(cfg.BearerToken))
	write("bearer_token_file", cleanFile(cfg.BearerTokenFile))

	if cfg.BasicAuth != nil {
		write("basic.username", cfg.BasicAuth.Username)
		write("basic.username_file", cleanFile(cfg.BasicAuth.UsernameFile))
		write("basic.username_ref", cfg.BasicAuth.UsernameRef)
		write("basic.password", string(cfg.BasicAuth.Password))
		write("basic.password_file", cleanFile(cfg.BasicAuth.PasswordFile))
		write("basic.password_ref", cfg.BasicAuth.PasswordRef)
	}
	if cfg.Authorization != nil {
		authType := strings.TrimSpace(cfg.Authorization.Type)
		if authType == "" {
			authType = "Bearer"
		}
		write("auth.type", authType)
		write("auth.credentials", string(cfg.Authorization.Credentials))
		write("auth.credentials_file", cleanFile(cfg.Authorization.CredentialsFile))
		write("auth.credentials_ref", cfg.Authorization.CredentialsRef)
	}
	if cfg.OAuth2 != nil {
		write("oauth2.client_id", cfg.OAuth2.ClientID)
		write("oauth2.client_secret", string(cfg.OAuth2.ClientSecret))
		write("oauth2.client_secret_file", cleanFile(cfg.OAuth2.ClientSecretFile))
		write("oauth2.client_secret_ref", cfg.OAuth2.ClientSecretRef)
		write("oauth2.cert_key_id", cfg.OAuth2.ClientCertificateKeyID)
		write("oauth2.cert_key", string(cfg.OAuth2.ClientCertificateKey))
		write("oauth2.cert_key_file", cleanFile(cfg.OAuth2.ClientCertificateKeyFile))
		write("oauth2.cert_key_ref", cfg.OAuth2.ClientCertificateKeyRef)
		write("oauth2.grant_type", cfg.OAuth2.GrantType)
		write("oauth2.sig_alg", cfg.OAuth2.SignatureAlgorithm)
		write("oauth2.iss", cfg.OAuth2.Iss)
		write("oauth2.audience", cfg.OAuth2.Audience)
		if len(cfg.OAuth2.Claims) > 0 {
			claimsJSON, err := json.Marshal(cfg.OAuth2.Claims)
			if err != nil {
				return "", err
			}
			write("oauth2.claims", string(claimsJSON))
		}
		write("oauth2.scopes", strings.Join(cfg.OAuth2.Scopes, ","))
		write("oauth2.token_url", cfg.OAuth2.TokenURL)
		writeSortedStringMap(&sb, "oauth2.ep.", cfg.OAuth2.EndpointParams)
		writeTLSConfig(&sb, "oauth2.tls.", cfg.OAuth2.TLSConfig)
		if err := writeProxyConfig(&sb, "oauth2.proxy.", cfg.OAuth2.ProxyConfig); err != nil {
			return "", err
		}
	}

	writeTLSConfig(&sb, "tls.", cfg.TLSConfig)
	if err := writeProxyConfig(&sb, "proxy.", cfg.ProxyConfig); err != nil {
		return "", err
	}
	if cfg.HTTPHeaders != nil {
		keys := make([]string, 0, len(cfg.HTTPHeaders.Headers))
		for k := range cfg.HTTPHeaders.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h := cfg.HTTPHeaders.Headers[k]
			write("hdr."+k+".values", strings.Join(h.Values, "\x00"))
			secrets := make([]string, len(h.Secrets))
			for i, s := range h.Secrets {
				secrets[i] = string(s)
			}
			write("hdr."+k+".secrets", strings.Join(secrets, "\x00"))
			files := make([]string, len(h.Files))
			for i, f := range h.Files {
				files[i] = cleanFile(f)
			}
			write("hdr."+k+".files", strings.Join(files, "\x00"))
		}
	}

	return sb.String(), nil
}

func writeTLSConfig(sb *strings.Builder, prefix string, tlsCfg config.TLSConfig) {
	fmt.Fprintf(sb, "%sca=%s;%scert=%s;%skey=%s;%sca_file=%s;%scert_file=%s;%skey_file=%s;%sca_ref=%s;%scert_ref=%s;%skey_ref=%s;%sserver_name=%s;%sinsecure=%t;%smin=%d;%smax=%d;",
		prefix, tlsCfg.CA,
		prefix, tlsCfg.Cert,
		prefix, string(tlsCfg.Key),
		prefix, cleanFile(tlsCfg.CAFile),
		prefix, cleanFile(tlsCfg.CertFile),
		prefix, cleanFile(tlsCfg.KeyFile),
		prefix, tlsCfg.CARef,
		prefix, tlsCfg.CertRef,
		prefix, tlsCfg.KeyRef,
		prefix, tlsCfg.ServerName,
		prefix, tlsCfg.InsecureSkipVerify,
		prefix, tlsCfg.MinVersion,
		prefix, tlsCfg.MaxVersion,
	)
}

func writeProxyConfig(sb *strings.Builder, prefix string, proxyCfg config.ProxyConfig) error {
	// Ensure no pre-populated unexported proxyFunc differs silently.
	v := reflect.ValueOf(proxyCfg)
	if f := v.FieldByName("proxyFunc"); f.IsValid() && !f.IsNil() {
		return errors.New("custom proxyFunc is not comparable")
	}
	proxyURL := ""
	if proxyCfg.ProxyURL.URL != nil {
		proxyURL = proxyCfg.ProxyURL.String()
	}
	fmt.Fprintf(sb, "%surl=%s;%sno_proxy=%s;%sfrom_env=%t;", prefix, proxyURL, prefix, proxyCfg.NoProxy, prefix, proxyCfg.ProxyFromEnvironment)
	if len(proxyCfg.ProxyConnectHeader) > 0 {
		keys := make([]string, 0, len(proxyCfg.ProxyConnectHeader))
		for k := range proxyCfg.ProxyConnectHeader {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			vals := make([]string, len(proxyCfg.ProxyConnectHeader[k]))
			for i, s := range proxyCfg.ProxyConnectHeader[k] {
				vals[i] = string(s)
			}
			fmt.Fprintf(sb, "%shdr.%s=%s;", prefix, k, strings.Join(vals, "\x00"))
		}
	}
	return nil
}

func writeSortedStringMap(sb *strings.Builder, prefix string, m map[string]string) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(sb, "%s%s=%s;", prefix, k, m[k])
	}
}

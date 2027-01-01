package download

import (
	"context"
	"crypto/md5" //nolint:gosec
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

const (
	maxRetries   = 3
	maxJSON      = 32 << 20
	stallTimeout = 60 * time.Second
)

type Options struct {
	Format    string
	UserAgent string
	ClientID  string
	BaseURL   string
	HTTP      *http.Client
	Limiter   *rate.Limiter
	Sleep     func(context.Context, time.Duration) error
}

type fetcher struct {
	hc      *http.Client
	ua      string
	limiter *rate.Limiter
	sleep   func(context.Context, time.Duration) error
	domain  string
	base    *url.URL
}

type statusError struct{ Status int }

func (e *statusError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

func newFetcher(o Options, defBase, domain string) (*fetcher, error) {
	if o.BaseURL == "" {
		o.BaseURL = defBase
	}
	base, err := url.Parse(o.BaseURL)
	if err != nil {
		return nil, err
	}
	f := &fetcher{ua: o.UserAgent, limiter: o.Limiter, sleep: o.Sleep, domain: domain, base: base}
	if f.ua == "" {
		f.ua = "likedsorter"
	}
	if f.limiter == nil {
		f.limiter = rate.NewLimiter(rate.Every(time.Second), 2)
	}
	if f.sleep == nil {
		f.sleep = sleepCtx
	}
	hc := http.Client{}
	if o.HTTP != nil {
		hc = *o.HTTP
	}
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("redirecionamentos demais")
		}
		return f.check(req.URL)
	}
	f.hc = &hc
	return f, nil
}

func (f *fetcher) check(u *url.URL) error {
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "https" && (host == f.domain || strings.HasSuffix(host, "."+f.domain)) {
		return nil
	}
	if u.Scheme == f.base.Scheme && u.Host == f.base.Host {
		return nil
	}
	return fmt.Errorf("endereço fora de %s recusado: %s://%s", f.domain, u.Scheme, u.Host)
}

func (f *fetcher) open(ctx context.Context, raw string) (*http.Response, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("endereço inválido")
	}
	if err := f.check(u); err != nil {
		return nil, err
	}
	if err := f.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, errors.New("endereço inválido")
	}
	req.Header.Set("User-Agent", f.ua)
	resp, err := f.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("%s: %w", u.Host, err)
	}
	return resp, nil
}

func (f *fetcher) retry(ctx context.Context, fn func() (wait time.Duration, err error)) error {
	for attempt := 0; ; attempt++ {
		wait, err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var se *statusError
		if errors.As(err, &se) && se.Status != http.StatusTooManyRequests && se.Status < 500 {
			return err
		}
		var perm *permanentError
		if errors.As(err, &perm) {
			return perm.err
		}
		if attempt >= maxRetries {
			return fmt.Errorf("desistindo após %d tentativas: %w", attempt+1, err)
		}
		if wait == 0 {
			wait = time.Duration(2<<attempt) * time.Second
		}
		if err := f.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }

func retryAfter(h http.Header) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 && s <= 120 {
		return time.Duration(s) * time.Second
	}
	return 0
}

func (f *fetcher) json(ctx context.Context, raw string, out any) error {
	return f.retry(ctx, func() (time.Duration, error) {
		rctx, cancel := context.WithTimeout(ctx, stallTimeout)
		defer cancel()
		resp, err := f.open(rctx, raw)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return retryAfter(resp.Header), &statusError{resp.StatusCode}
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON))
		if err != nil {
			return 0, err
		}
		if err := json.Unmarshal(body, out); err != nil {
			return 0, &permanentError{fmt.Errorf("resposta inesperada de %s: %w", f.domain, err)}
		}
		return 0, nil
	})
}

func (f *fetcher) file(ctx context.Context, t Track, dst *os.File) error {
	return f.retry(ctx, func() (time.Duration, error) {
		if _, err := dst.Seek(0, io.SeekStart); err != nil {
			return 0, &permanentError{err}
		}
		if err := dst.Truncate(0); err != nil {
			return 0, &permanentError{err}
		}
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stall := time.AfterFunc(stallTimeout, cancel)
		defer stall.Stop()

		resp, err := f.open(rctx, t.URL)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return retryAfter(resp.Header), &statusError{resp.StatusCode}
		}
		if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/") || strings.HasPrefix(ct, "application/json") {
			return 0, &permanentError{fmt.Errorf("a fonte devolveu %s em vez de áudio", ct)}
		}
		sum := md5.New() //nolint:gosec
		n, err := io.Copy(io.MultiWriter(dst, sum), progressReader{resp.Body, func() { stall.Reset(stallTimeout) }})
		switch {
		case err != nil:
			return 0, err
		case n == 0:
			return 0, errors.New("arquivo vazio")
		case t.MD5 != "" && !strings.EqualFold(t.MD5, hex.EncodeToString(sum.Sum(nil))):
			return 0, errors.New("o MD5 não confere; transferência corrompida")
		}
		return 0, nil
	})
}

type progressReader struct {
	r    io.Reader
	tick func()
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.tick()
	}
	return n, err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type flex []string

func (f *flex) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*f = nil
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	for _, e := range list {
		switch x := e.(type) {
		case string:
			*f = append(*f, x)
		case float64:
			*f = append(*f, strconv.FormatFloat(x, 'f', -1, 64))
		case bool:
			*f = append(*f, strconv.FormatBool(x))
		}
	}
	return nil
}

func (f flex) first() string {
	if len(f) == 0 {
		return ""
	}
	return strings.TrimSpace(f[0])
}

func leadingInt(s string) int {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil || n > 9999 {
		return 0
	}
	return n
}

func yearOf(s string) string {
	if len(s) >= 4 && leadingInt(s[:4]) >= 1000 {
		return s[:4]
	}
	return ""
}

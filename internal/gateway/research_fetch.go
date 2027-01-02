package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"code.dny.dev/ssrf"
)

const researchPort = 443

var (
	researchGuard      = ssrf.New(ssrf.WithPorts(researchPort))
	errResearchMissing = errors.New("unknown research source")
	errResearchBusy    = errors.New("research capacity reached")
	errResearchPage    = errors.New("research page unavailable")
)

type researchFetcher struct {
	policy    ResearchPolicy
	slots     chan struct{}
	lookup    func(context.Context, string, string) ([]netip.Addr, error)
	transport *http.Transport
}

type researchPage struct {
	Title       string `json:"title,omitempty"`
	Published   string `json:"published,omitempty"`
	links       []string
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	RetrievedAt time.Time `json:"retrieved_at"`
	ContentType string    `json:"content_type"`
	SHA256      string    `json:"sha256"`
	Text        string    `json:"text"`
	Truncated   bool      `json:"truncated"`
}

func newResearchFetcher(policy ResearchPolicy, headerBytes int64) *researchFetcher {
	policy.Sources = maps.Clone(policy.Sources)
	for name, source := range policy.Sources {
		source.Users = slices.Clone(source.Users)
		policy.Sources[name] = source
	}

	if policy.Web != nil {
		web := *policy.Web
		web.Users = maps.Clone(web.Users)
		web.Providers = maps.Clone(web.Providers)
		for name, grant := range web.Users {
			grant.Hosts = slices.Clone(grant.Hosts)
			grant.Providers = slices.Clone(grant.Providers)
			web.Users[name] = grant
		}
		if web.Reports != nil {
			web.Reports = new(*web.Reports)
		}
		policy.Web = &web
	}

	dialer := &net.Dialer{Control: researchGuard.Safe}
	return &researchFetcher{
		policy: policy, slots: make(chan struct{}, policy.MaxConcurrent), lookup: net.DefaultResolver.LookupNetIP,
		transport: &http.Transport{
			DialContext: dialer.DialContext, DisableKeepAlives: true, DisableCompression: true,
			MaxResponseHeaderBytes: headerBytes, TLSHandshakeTimeout: time.Duration(policy.Timeout),
		},
	}
}

func (fetcher *researchFetcher) fetch(ctx context.Context, username, name string) (*researchPage, error) {
	source, ok := fetcher.policy.Sources[name]
	if !ok || !slices.Contains(source.Users, username) {
		return nil, errResearchMissing
	}

	select {
	case fetcher.slots <- struct{}{}:
		defer func() { <-fetcher.slots }()
	default:
		return nil, errResearchBusy
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(fetcher.policy.Timeout))
	defer cancel()
	page, err := fetcher.readPage(ctx, source.URL)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err != nil {
		return nil, err
	}

	page.Name = name
	return page, nil
}

func (fetcher *researchFetcher) readPage(ctx context.Context, address string) (*researchPage, error) {
	return fetcher.retrieve(ctx, address, nil, 0)
}

func (fetcher *researchFetcher) retrieve(ctx context.Context, address string, grant *ResearchGrant, redirects int) (*researchPage, error) {
	if grant != nil && !grant.allows(address) {
		return nil, errResearchPage
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errResearchPage
	}

	req.Header.Set("Accept", "text/plain, text/html")
	response, err := fetcher.publicRequest(ctx, req)
	if err != nil {
		return nil, errResearchPage
	}

	if redirects > 0 && slices.Contains([]int{301, 302, 303, 307, 308}, response.StatusCode) {
		response.Body.Close()
		location, err := response.Location()
		if err != nil || len(response.Header.Values("Location")) != 1 {
			return nil, errResearchPage
		}

		return fetcher.retrieve(ctx, location.String(), grant, redirects-1)
	}

	data, err := fetcher.readBody(response)
	if err != nil {
		return nil, err
	}

	var page researchPage
	if grant != nil {
		page.URL = address
	}

	if err := page.extract(response.Header.Get("Content-Type"), data, int(fetcher.policy.TextBytes)); err != nil {
		return nil, err
	}

	digest := sha256.Sum256(data)
	page.SHA256 = hex.EncodeToString(digest[:])
	page.URL = address
	page.RetrievedAt = time.Now().UTC()
	return &page, nil
}

func (fetcher *researchFetcher) publicRequest(ctx context.Context, req *http.Request) (*http.Response, error) {
	transport := fetcher.transport.Clone()
	if !(ResearchGrant{Public: true}).allows(req.URL.String()) {
		return nil, errResearchPage
	}

	answers, err := fetcher.lookup(ctx, "ip", req.URL.Hostname()+".")
	if err != nil || len(answers) == 0 {
		return nil, errResearchPage
	}

	for _, answer := range answers {
		if !answer.IsValid() || answer.Zone() != "" || researchGuard.SafeAddr(answer.Unmap()) != nil {
			return nil, errResearchPage
		}
	}

	target := netip.AddrPortFrom(answers[0].Unmap(), researchPort)
	transport.DialContext = func(_ context.Context, network, _ string) (net.Conn, error) {
		return fetcher.transport.DialContext(ctx, network, target.String())
	}
	return transport.RoundTrip(req)
}

func (fetcher *researchFetcher) readBody(response *http.Response) ([]byte, error) {
	defer response.Body.Close()
	limit := int64(fetcher.policy.ResponseBytes)
	if response.StatusCode != http.StatusOK || response.ContentLength > limit || len(response.Header.Values("Content-Type")) != 1 || len(response.Header.Values("Content-Encoding")) != 0 {
		return nil, errResearchPage
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errResearchPage
	}

	return data, nil
}

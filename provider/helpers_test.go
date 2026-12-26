package provider

import (
	"net/http"
	"time"
)

type (
	MapperOption  = func(*IDMapper)
	AniListOption = func(*AniListClient)
	MALOption     = func(*MALClient)
)

func configured[T any](c *T, opts []func(*T)) *T {
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func testMapper(opts ...MapperOption) *IDMapper {
	return configured(newIDMapper("test", nil), opts)
}

// waitForRefresh returns once no refresh of the ID map is running.
func waitForRefresh(m *IDMapper) {
	m.refreshing <- struct{}{}
	<-m.refreshing
}

func testAniList(opts ...AniListOption) *AniListClient {
	return configured(newAniListClient("test", nil), opts)
}

func testMAL(opts ...MALOption) *MALClient {
	return configured(newMALClient("test", nil), opts)
}

func WithMappingURL(u string) MapperOption       { return func(m *IDMapper) { m.sourceURL = u } }
func WithMappingCachePath(p string) MapperOption { return func(m *IDMapper) { m.cachePath = p } }
func WithMappingMinEntries(n int) MapperOption   { return func(m *IDMapper) { m.minEntries = n } }
func WithMappingClock(fn func() time.Time) MapperOption {
	return func(m *IDMapper) { m.now = fn }
}

func WithAniListEndpoint(u string) AniListOption { return func(c *AniListClient) { c.endpoint = u } }
func WithAniListBatchWindow(d time.Duration) AniListOption {
	return func(c *AniListClient) { c.batchWindow = d }
}
func WithAniListClock(fn func() time.Time) AniListOption {
	return func(c *AniListClient) { c.now = fn }
}

func WithJikanBaseURL(u string) MALOption { return func(c *MALClient) { c.jikanBase = u } }
func WithMALBaseURL(u string) MALOption   { return func(c *MALClient) { c.malBase = u } }
func WithMALHTTPClient(hc *http.Client) MALOption {
	return func(c *MALClient) { c.httpClient = hc }
}
func WithMALClock(fn func() time.Time) MALOption { return func(c *MALClient) { c.now = fn } }

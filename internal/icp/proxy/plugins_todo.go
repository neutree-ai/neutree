package proxy

// TODO: Check quota and rate limits on request. Register a concurrency slot's
// release with rc.Defer only after acquiring it.
type quotaPlugin struct{}

func (quotaPlugin) OnRequest(*RequestContext) error { return nil }

// TODO: Record Prometheus metrics for every final outcome, including rejections.
type metricsPlugin struct{}

func (metricsPlugin) OnComplete(*RequestContext) {}

var (
	_ IngressHook  = (*modelAccessPlugin)(nil)
	_ RequestHook  = (*modelAccessPlugin)(nil)
	_ RequestHook  = quotaPlugin{}
	_ CompleteHook = metricsPlugin{}
)

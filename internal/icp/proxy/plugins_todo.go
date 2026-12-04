package proxy

// TODO: Authenticate on ingress, then authorize access to the unpacked model.
type modelAccessPlugin struct{}

func (modelAccessPlugin) OnIngress(*RequestContext) error { return nil }
func (modelAccessPlugin) OnRequest(*RequestContext) error { return nil }

// TODO: Check quota and rate limits on request. Register a concurrency slot's
// release with rc.Defer only after acquiring it.
type quotaPlugin struct{}

func (quotaPlugin) OnRequest(*RequestContext) error { return nil }

// TODO: Record Prometheus metrics for every final outcome, including rejections.
type metricsPlugin struct{}

func (metricsPlugin) OnComplete(*RequestContext) {}

var (
	_ IngressHook  = modelAccessPlugin{}
	_ RequestHook  = modelAccessPlugin{}
	_ RequestHook  = quotaPlugin{}
	_ CompleteHook = metricsPlugin{}
)

package proxy

import (
	"fmt"
	"io"
)

func (s *Server) metrics(w io.Writer) {
	if v, ok := s.Sink.(*VectorSink); ok {
		fmt.Fprintf(w,
			"# TYPE neutree_vector_dropped_total counter\nneutree_vector_dropped_total %d\n"+
				"# TYPE neutree_vector_failed_total counter\nneutree_vector_failed_total %d\n",
			v.Dropped.Load(), v.Failed.Load(),
		)
	}

	for _, writer := range s.MetricsWriters {
		if writer != nil {
			writer(w)
		}
	}
}

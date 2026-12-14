package costcsv

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/neutree-ai/neutree/pkg/client"
)

func TestRowCarriesPriceVersion(t *testing.T) {
	i := indexOf(t, "price_version")

	row := Row(client.CostDetailRow{Price: &client.CostPrice{Version: 3, Mode: "unified", Currency: "CNY", Unified: "2"}})
	assert.Len(t, row, len(Header))
	assert.Equal(t, "3", row[i])

	assert.Empty(t, Row(client.CostDetailRow{})[i], "an unpriced row has no version")
}

func indexOf(t *testing.T, col string) int {
	t.Helper()

	for i, h := range Header {
		if h == col {
			return i
		}
	}

	t.Fatalf("column %s missing", col)

	return -1
}

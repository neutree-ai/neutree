package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/pkg/errors"
)

// BenchmarkGatewayKey derives the gateway key of a benchmark. neutree-core
// registers it with the gateway and neutree-api hands it to the job, so it does
// not have to be stored.
func BenchmarkGatewayKey(jwtSecret string, benchmarkID, jobID int) (string, error) {
	// Anybody could derive the key from an empty secret.
	if jwtSecret == "" || benchmarkID == 0 || jobID == 0 {
		return "", errors.New("a benchmark key needs the JWT secret, a benchmark and a job")
	}

	mac := hmac.New(sha256.New, deriveKey(jwtSecret, "benchmark-gateway-key"))
	fmt.Fprintf(mac, "%d:%d", benchmarkID, jobID)

	return "bench_" + hex.EncodeToString(mac.Sum(nil)), nil
}

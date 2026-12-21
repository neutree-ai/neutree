package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/pkg/errors"
)

// jobArtifactTokenType is the typ claim of a job artifact token. The token
// proves which job the caller is: a job uploads its artifacts with it, and the
// job of a dataset or a benchmark also reads its inputs with it.
const jobArtifactTokenType = "job-artifact"

// JobArtifactClaims are the claims of a job artifact upload token.
type JobArtifactClaims struct {
	Type      string `json:"typ"`
	JobID     int    `json:"job_id"`
	Workspace string `json:"workspace"`
	jwt.RegisteredClaims
}

// jobArtifactKey derives the signing key from the JWT secret. PostgREST and
// the API accept any token signed with the secret itself, so a token signed
// with the derived key works only on the routes that verify it with this key.
func jobArtifactKey(jwtSecret string) []byte {
	return deriveKey(jwtSecret, "job-artifact")
}

func deriveKey(jwtSecret, purpose string) []byte {
	mac := hmac.New(sha256.New, []byte(jwtSecret))
	mac.Write([]byte(purpose))

	return mac.Sum(nil)
}

// SignJobArtifactToken issues an upload token for one job.
func SignJobArtifactToken(jwtSecret string, jobID int, workspace string, expiresAt time.Time) (string, error) {
	claims := JobArtifactClaims{
		Type:             jobArtifactTokenType,
		JobID:            jobID,
		Workspace:        workspace,
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(expiresAt)},
	}

	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(jobArtifactKey(jwtSecret))
	if err != nil {
		return "", errors.Wrap(err, "failed to sign job artifact token")
	}

	return token, nil
}

// VerifyJobArtifactToken checks the signature, the expiry and the token type.
func VerifyJobArtifactToken(jwtSecret, token string) (*JobArtifactClaims, error) {
	claims := &JobArtifactClaims{}

	_, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (interface{}, error) {
		return jobArtifactKey(jwtSecret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	if err != nil {
		return nil, errors.Wrap(err, "invalid job artifact token")
	}

	if claims.ExpiresAt == nil {
		return nil, errors.New("invalid job artifact token: no expiry")
	}

	if claims.Type != jobArtifactTokenType || claims.JobID == 0 {
		return nil, errors.New("invalid job artifact token: not a job artifact token")
	}

	return claims, nil
}

// JobFromRequest identifies the job that sent a request. Every error means that
// the caller is not authenticated.
func JobFromRequest(r *http.Request, jwtSecret string) (*JobArtifactClaims, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil, errors.New("missing job artifact token")
	}

	return VerifyJobArtifactToken(jwtSecret, token)
}

// OwnerJobStatus returns the HTTP status for a job that asks for the inputs of
// a resource. jobID is the job in the status of the resource, which users
// cannot write; running and ended describe the phase of the resource.
// 409 means that the job is not recorded yet, so the caller retries.
func (c *JobArtifactClaims) OwnerJobStatus(jobID int, running, ended bool) int {
	switch {
	case jobID == 0 && !ended:
		return http.StatusConflict
	case running && jobID != 0 && jobID == c.JobID:
		return http.StatusOK
	default:
		return http.StatusForbidden
	}
}

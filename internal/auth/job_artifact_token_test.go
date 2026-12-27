package auth

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testJobArtifactSecret = "test-jwt-secret"

func TestJobArtifactToken_RoundTrip(t *testing.T) {
	token, err := SignJobArtifactToken(testJobArtifactSecret, 42, "default", time.Now().Add(time.Hour))
	require.NoError(t, err)

	claims, err := VerifyJobArtifactToken(testJobArtifactSecret, token)
	require.NoError(t, err)
	assert.Equal(t, 42, claims.JobID)
	assert.Equal(t, "default", claims.Workspace)
	assert.Equal(t, jobArtifactTokenType, claims.Type)
}

func TestJobArtifactToken_Rejects(t *testing.T) {
	exp := jwt.NewNumericDate(time.Now().Add(time.Hour))

	signWith := func(key []byte, claims jwt.Claims) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
		require.NoError(t, err)

		return s
	}

	expired, err := SignJobArtifactToken(testJobArtifactSecret, 42, "default", time.Now().Add(-time.Minute))
	require.NoError(t, err)

	otherSecret, err := SignJobArtifactToken("another-secret", 42, "default", time.Now().Add(time.Hour))
	require.NoError(t, err)

	tests := map[string]string{
		"expired":      expired,
		"other secret": otherSecret,
		// A normal service token is signed with the secret itself, not the derived key.
		"signed with the jwt secret": signWith([]byte(testJobArtifactSecret),
			JobArtifactClaims{Type: jobArtifactTokenType, JobID: 42, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: exp}}),
		"wrong typ": signWith(jobArtifactKey(testJobArtifactSecret),
			JobArtifactClaims{Type: "session", JobID: 42, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: exp}}),
		"no expiry": signWith(jobArtifactKey(testJobArtifactSecret),
			JobArtifactClaims{Type: jobArtifactTokenType, JobID: 42}),
		"no job id": signWith(jobArtifactKey(testJobArtifactSecret),
			JobArtifactClaims{Type: jobArtifactTokenType, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: exp}}),
		"garbage": "not-a-jwt",
	}

	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := VerifyJobArtifactToken(testJobArtifactSecret, token)
			assert.Error(t, err)
		})
	}
}

func TestJobArtifactToken_RejectsOtherAlgorithm(t *testing.T) {
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS512, JobArtifactClaims{
		Type: jobArtifactTokenType, JobID: 42,
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
	}).SignedString(jobArtifactKey(testJobArtifactSecret))
	require.NoError(t, err)

	_, err = VerifyJobArtifactToken(testJobArtifactSecret, s)
	assert.Error(t, err)
}

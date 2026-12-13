package middleware

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/pkg/callerlookup"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type Dependencies struct {
	Config  AuthConfig
	Storage storage.Storage
}

// errAPIKeyStateUnknown marks a failure to determine whether an API key is still
// valid, as opposed to having determined that it is not. Authentication fails
// closed either way; the distinction only decides the status code the caller sees.
var errAPIKeyStateUnknown = errors.New("failed to verify API key")

// errSessionStateUnknown marks a failure to determine whether the session of a
// user token still stands. Like errAPIKeyStateUnknown it fails closed with 500,
// not 401: a client that sees 401 drops its session, which an outage of the
// session check should not cause.
var errSessionStateUnknown = errors.New("failed to verify session")

// errSessionEnded refuses a user token whose session was ended (logout, or the
// user deactivated) or whose user is banned or deleted.
var errSessionEnded = errors.New("session has ended")

// AuthConfig holds the configuration for JWT authentication
type AuthConfig struct {
	JwtSecret string
}

// Claims represents the JWT claims structure
type Claims struct {
	UserID string `json:"sub"`
	Email  string `json:"email,omitempty"`
	// SessionID is the GoTrue session the token belongs to. GoTrue puts it in
	// every access token it issues; tokens minted with the JWT secret (the
	// service_role token) have none.
	SessionID string `json:"session_id,omitempty"`
	// AppMetadata is the user's GoTrue app_metadata, which only admins can write.
	AppMetadata map[string]any `json:"app_metadata,omitempty"`
	jwt.RegisteredClaims
}

type ParsedInfo struct {
	UserID string  `json:"user_id"`
	KeyID  *string `json:"key_id,omitempty"`
}

type SelfContainedPayload struct {
	UserID    string `json:"user_id"`
	KeyID     string `json:"key_id"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

func Auth(deps Dependencies) gin.HandlerFunc {
	sessions := newSessionCache(sessionCacheTTL, time.Now)

	return func(c *gin.Context) {
		// Extract token from Authorization header
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.JSON(http.StatusUnauthorized, gin.H{
				"error": "Authorization header is required",
			})
			c.Abort()

			return
		}

		var parsedInfo *ParsedInfo
		var err error
		var is_api_key bool

		// Prometheus-style senders (vmalert) can only send an API key as a bearer token.
		apiKey := strings.TrimPrefix(authHeader, "Bearer ")

		switch {
		case strings.HasPrefix(apiKey, "sk_"):
			parsedInfo, err = parseApiKey(apiKey, deps.Config, deps.Storage)
			is_api_key = true
		case strings.HasPrefix(authHeader, "Bearer "):
			parsedInfo, err = parseBearerToken(deps.Config, authHeader, deps.Storage, sessions)
			is_api_key = false
		default:
			err = errors.New("invalid Authorization header format")
		}

		if err != nil {
			// Why the key was refused stays server-side when the cause is a storage
			// failure: the detail describes control-plane internals, not the request.
			if errors.Is(err, errAPIKeyStateUnknown) {
				klog.Errorf("Failed to verify API key: %v", err)
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": errAPIKeyStateUnknown.Error(),
				})
				c.Abort()

				return
			}

			if errors.Is(err, errSessionStateUnknown) {
				klog.Errorf("Failed to verify session: %v", err)
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": errSessionStateUnknown.Error(),
				})
				c.Abort()

				return
			}

			c.JSON(http.StatusUnauthorized, gin.H{
				"error": err.Error(),
			})
			c.Abort()

			return
		}

		// Set user information in context
		c.Set("user_id", parsedInfo.UserID)

		// For API key authentication, generate a postgrest token
		if is_api_key {
			postgrestToken, err := GeneratePostgrestToken(parsedInfo.UserID, parsedInfo.KeyID, deps.Config.JwtSecret)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "Failed to generate authentication token",
				})
				c.Abort()

				return
			}

			c.Set(callerlookup.PostgrestTokenKey, postgrestToken)
		}

		c.Next()
	}
}

func parseBearerToken(config AuthConfig, authHeader string, store storage.Storage, sessions *sessionCache) (*ParsedInfo, error) {
	claims, err := ParseBearerClaims(config, authHeader)
	if err != nil {
		return nil, err
	}

	if err := verifySessionActive(store, sessions, claims); err != nil {
		return nil, err
	}

	return &ParsedInfo{
		UserID: claims.UserID,
	}, nil
}

// ParseBearerClaims validates a "Bearer <GoTrue JWT>" header and returns its claims.
func ParseBearerClaims(config AuthConfig, authHeader string) (*Claims, error) {
	// Extract the token
	tokenString := strings.TrimPrefix(authHeader, "Bearer ")
	if tokenString == "" {
		return nil, errors.New("token is required")
	}

	// Parse and validate the token
	token, err := jwt.ParseWithClaims(tokenString, &Claims{}, func(token *jwt.Token) (interface{}, error) {
		// Validate the signing method
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, jwt.ErrSignatureInvalid
		}

		return []byte(config.JwtSecret), nil
	})

	if err != nil || !token.Valid {
		return nil, errors.New("invalid token")
	}

	// Extract claims
	claims, ok := token.Claims.(*Claims)
	if !ok {
		return nil, errors.New("invalid token claims")
	}

	return claims, nil
}

func parseApiKey(authHeader string, config AuthConfig, store storage.Storage) (*ParsedInfo, error) {
	payload, err := parseSelfContainedAPIKey(authHeader, config.JwtSecret)
	if err != nil {
		return nil, err
	}

	if err = verifyAPIKeyNotRevoked(store, payload.KeyID, authHeader); err != nil {
		return nil, err
	}

	return &ParsedInfo{
		UserID: payload.UserID,
		KeyID:  &payload.KeyID,
	}, nil
}

// verifyAPIKeyNotRevoked confirms the key backing a self-contained token is still
// live.
//
// The signature proves who issued the token and the embedded expiry bounds its
// natural lifetime, but neither says anything about whether the key has since been
// revoked: deleting or disabling a key only changes database and gateway state. So
// without this read a deleted or disabled key keeps working against the control
// plane until its own expiry, and keys created without expires_in never expire at
// all (NEU-600).
//
// Identity still comes from the signed payload — this read only establishes
// liveness, so it queries by primary key and no field of the returned row is
// trusted for identity. Any failure to reach the store denies the request: a
// revocation check that fails open is not a revocation check.
//
// The presented value must also be the key's current value: rotation replaces
// it, and the signature alone would keep the rotated-out value valid.
func verifyAPIKeyNotRevoked(store storage.Storage, keyID string, presented string) error {
	if store == nil {
		return fmt.Errorf("%w: no storage configured", errAPIKeyStateUnknown)
	}

	apiKey, err := store.GetApiKey(keyID)
	if err != nil {
		if errors.Is(err, storage.ErrResourceNotFound) {
			return errors.New("API key has been revoked")
		}

		return fmt.Errorf("%w: %s", errAPIKeyStateUnknown, err.Error())
	}

	if apiKey.Metadata != nil && apiKey.Metadata.DeletionTimestamp != "" {
		return errors.New("API key has been revoked")
	}

	if apiKey.Status == nil || apiKey.Status.SkValue == "" ||
		subtle.ConstantTimeCompare([]byte(apiKey.Status.SkValue), []byte(presented)) != 1 {
		return errors.New("API key has been revoked")
	}

	if apiKey.Spec != nil && apiKey.Spec.Limits != nil && apiKey.Spec.Limits.Disabled {
		return errors.New("API key is disabled")
	}

	ownerActive, err := store.ApiKeyOwnerActive(keyID)
	if err != nil {
		return fmt.Errorf("%w: %s", errAPIKeyStateUnknown, err.Error())
	}

	if !ownerActive {
		return errors.New("the owner of the API key is deactivated")
	}

	return nil
}

func parseSelfContainedAPIKey(apiKey string, jwtSecret string) (*SelfContainedPayload, error) {
	if !strings.HasPrefix(apiKey, "sk_") {
		return nil, errors.New("invalid API key format")
	}

	if jwtSecret == "" {
		return nil, errors.New("JWT secret not provided")
	}

	// Decode base64url (convert back from URL-safe encoding)
	b64Data := strings.ReplaceAll(strings.ReplaceAll(apiKey[3:], "-", "+"), "_", "/")
	// Add padding if needed
	for len(b64Data)%4 != 0 {
		b64Data += "="
	}

	combinedData, err := base64.StdEncoding.DecodeString(b64Data)
	if err != nil {
		return nil, fmt.Errorf("failed to decode API key data: %w", err)
	}

	// The last 16 bytes are the truncated HMAC signature
	if len(combinedData) < 16 {
		return nil, errors.New("invalid API key: too short")
	}

	encryptedData := combinedData[:len(combinedData)-16]
	signature := combinedData[len(combinedData)-16:]

	// Verify HMAC signature (compare truncated signatures)
	expectedSignature := createHMAC(encryptedData, jwtSecret)[:16]

	if !hmac.Equal(signature, expectedSignature) {
		return nil, errors.New("invalid API key signature")
	}

	// Decrypt using AES
	payloadBytes, err := decryptAESPayload(encryptedData, jwtSecret)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt payload: %w", err)
	}

	// Payload: user_id (16) + key_id (16) + expires_at (8), preceded by an
	// 8-byte nonce in values issued since rotation was added.
	switch len(payloadBytes) {
	case 40:
	case 48:
		payloadBytes = payloadBytes[8:]
	default:
		return nil, fmt.Errorf("invalid payload length: expected 40 or 48 bytes, got %d", len(payloadBytes))
	}

	// Extract UUIDs (add hyphens back)
	userIDBytes := payloadBytes[0:16]
	keyIDBytes := payloadBytes[16:32]
	expiresAtBytes := payloadBytes[32:40]

	userID := fmt.Sprintf("%x-%x-%x-%x-%x",
		userIDBytes[0:4], userIDBytes[4:6], userIDBytes[6:8], userIDBytes[8:10], userIDBytes[10:16])
	keyID := fmt.Sprintf("%x-%x-%x-%x-%x",
		keyIDBytes[0:4], keyIDBytes[4:6], keyIDBytes[6:8], keyIDBytes[8:10], keyIDBytes[10:16])

	// Extract expires_at (8-byte big-endian timestamp)
	expiresAt := int64(0)
	for i := 0; i < 8; i++ {
		expiresAt = (expiresAt << 8) | int64(expiresAtBytes[i])
	}

	// Check expiration
	if expiresAt > 0 && time.Now().Unix() > expiresAt {
		return nil, errors.New("API key has expired")
	}

	return &SelfContainedPayload{
		UserID:    userID,
		KeyID:     keyID,
		IssuedAt:  0, // Not stored in compact format
		ExpiresAt: expiresAt,
	}, nil
}

func decryptAESPayload(encryptedData []byte, secret string) ([]byte, error) {
	// PostgreSQL's encrypt() function uses AES-CBC with PKCS padding and all-zero IV by default
	key := []byte(secret)

	// Match PostgreSQL's key length handling for AES variant selection
	// PostgreSQL uses AES-128 (16 bytes), AES-192 (24 bytes), or AES-256 (32 bytes)
	var finalKey []byte

	switch {
	case len(key) <= 16:
		// Pad to 16 bytes for AES-128
		finalKey = make([]byte, 16)
		copy(finalKey, key)
	case len(key) <= 24:
		// Pad to 24 bytes for AES-192
		finalKey = make([]byte, 24)
		copy(finalKey, key)
	default:
		// Use exactly 32 bytes for AES-256 (or truncate if longer)
		finalKey = make([]byte, 32)
		copy(finalKey, key)
	}

	key = finalKey

	// Create AES cipher
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("failed to create AES cipher: %w", err)
	}

	// Check minimum length (must be at least one block)
	if len(encryptedData) < aes.BlockSize {
		return nil, errors.New("encrypted data too short")
	}

	// Check if data length is multiple of block size (required for CBC)
	if len(encryptedData)%aes.BlockSize != 0 {
		return nil, errors.New("encrypted data length is not a multiple of block size")
	}

	// PostgreSQL's encrypt() uses all-zero IV by default
	iv := make([]byte, aes.BlockSize)

	// Create CBC decrypter
	mode := cipher.NewCBCDecrypter(block, iv)

	// Decrypt in-place
	decrypted := make([]byte, len(encryptedData))
	mode.CryptBlocks(decrypted, encryptedData)

	// Remove PKCS#7 padding
	return removePKCS7Padding(decrypted)
}

func removePKCS7Padding(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("data is empty")
	}

	// Last byte indicates padding length
	paddingLen := int(data[len(data)-1])

	// Validate padding length
	if paddingLen > len(data) || paddingLen == 0 {
		return nil, errors.New("invalid padding length")
	}

	// Check that all padding bytes have the same value
	for i := len(data) - paddingLen; i < len(data); i++ {
		if data[i] != byte(paddingLen) {
			return nil, errors.New("invalid padding")
		}
	}

	// Return data without padding
	result := data[:len(data)-paddingLen]

	return result, nil
}

func createHMAC(data []byte, secret string) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(data)

	return h.Sum(nil)
}

// GeneratePostgrestToken generates a minimal JWT token for postgrest authentication
func GeneratePostgrestToken(userID string, keyID *string, jwtSecret string) (string, error) {
	claims := jwt.MapClaims{
		"sub":        userID,
		"role":       "api_user",
		"api_key_id": keyID,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	tokenString, err := token.SignedString([]byte(jwtSecret))
	if err != nil {
		return "", fmt.Errorf("failed to generate postgrest token: %w", err)
	}

	return tokenString, nil
}

// GetUserID extracts user ID from Gin context
func GetUserID(c *gin.Context) (string, bool) {
	userID, exists := c.Get("user_id")
	if !exists {
		return "", false
	}

	userIDStr, ok := userID.(string)

	return userIDStr, ok
}

// GetPostgrestToken extracts postgrest token from Gin context
func GetPostgrestToken(c *gin.Context) (string, bool) {
	return callerlookup.PostgrestToken(c)
}

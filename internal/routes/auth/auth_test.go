package auth

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/supabase-community/gotrue-go/types"

	v1 "github.com/neutree-ai/neutree/api/v1"
	authmocks "github.com/neutree-ai/neutree/internal/auth/mocks"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestCreateUserSuccess(t *testing.T) {
	mockClient := authmocks.NewMockClient(t)
	userID := uuid.New()

	req := CreateUserRequest{
		Email:    "test@example.com",
		Password: "securePassword123",
		Username: "testuser",
	}

	expectedGoTrueUser := &types.AdminCreateUserResponse{
		User: types.User{
			ID:           userID,
			Email:        "test@example.com",
			UserMetadata: map[string]any{"username": "testuser"},
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		},
	}

	mockClient.On("AdminCreateUser", mock.MatchedBy(func(params types.AdminCreateUserRequest) bool {
		return params.Email == req.Email &&
			*params.Password == req.Password &&
			params.EmailConfirm == true &&
			params.UserMetadata["username"] == req.Username
	})).Return(expectedGoTrueUser, nil)

	resp, err := createUser(mockClient, req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, userID.String(), resp.ID)
	assert.Equal(t, "test@example.com", resp.Email)
	assert.Equal(t, "testuser", resp.Username)

	mockClient.AssertExpectations(t)
}

func TestCreateUserMissingUsername(t *testing.T) {
	mockClient := authmocks.NewMockClient(t)

	req := CreateUserRequest{
		Email:    "test@example.com",
		Password: "securePassword123",
		Username: "",
	}

	resp, err := createUser(mockClient, req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "username is required")

	mockClient.AssertNotCalled(t, "AdminCreateUser")
}

func TestHandleCreateUserMissingUsername(t *testing.T) {
	mockClient := authmocks.NewMockClient(t)
	router := gin.New()
	router.POST("/admin/users", handleCreateUser(&Dependencies{AuthClient: mockClient}))

	for _, body := range []string{
		`{"email":"test@example.com","password":"securePassword123"}`,
		`{"email":"test@example.com","password":"securePassword123","username":""}`,
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/users", strings.NewReader(body)))

		assert.Equal(t, http.StatusBadRequest, w.Code, body)
		assert.Contains(t, w.Body.String(), "Username", body)
	}

	mockClient.AssertNotCalled(t, "AdminCreateUser")
}

func TestCreateUserGoTrueAPIError(t *testing.T) {
	mockClient := authmocks.NewMockClient(t)

	req := CreateUserRequest{
		Email:    "test@example.com",
		Password: "securePassword123",
		Username: "testuser",
	}

	goTrueError := errors.New("user already exists")

	mockClient.On("AdminCreateUser", mock.Anything).Return(nil, goTrueError)

	resp, err := createUser(mockClient, req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "failed to create user in GoTrue")
	assert.Contains(t, err.Error(), "user already exists")

	mockClient.AssertExpectations(t)
}

func TestCreateUserUsernameInMetadata(t *testing.T) {
	mockClient := authmocks.NewMockClient(t)
	userID := uuid.New()

	req := CreateUserRequest{
		Email:    "test@example.com",
		Password: "securePassword123",
		Username: "customuser",
	}

	expectedGoTrueUser := &types.AdminCreateUserResponse{
		User: types.User{
			ID:           userID,
			Email:        "test@example.com",
			UserMetadata: map[string]any{"username": "customuser"},
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		},
	}

	mockClient.On("AdminCreateUser", mock.Anything).Return(expectedGoTrueUser, nil)

	resp, err := createUser(mockClient, req)

	assert.NoError(t, err)
	assert.Equal(t, "customuser", resp.Username)

	mockClient.AssertExpectations(t)
}

func TestCreateUserNoUsernameInMetadata(t *testing.T) {
	mockClient := authmocks.NewMockClient(t)
	userID := uuid.New()

	req := CreateUserRequest{
		Email:    "test@example.com",
		Password: "securePassword123",
		Username: "testuser",
	}

	expectedGoTrueUser := &types.AdminCreateUserResponse{
		User: types.User{
			ID:           userID,
			Email:        "test@example.com",
			UserMetadata: map[string]any{},
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		},
	}

	mockClient.On("AdminCreateUser", mock.Anything).Return(expectedGoTrueUser, nil)

	resp, err := createUser(mockClient, req)

	assert.NoError(t, err)
	assert.Equal(t, "", resp.Username)

	mockClient.AssertExpectations(t)
}

func TestCreateUserInvalidUsernameType(t *testing.T) {
	mockClient := authmocks.NewMockClient(t)
	userID := uuid.New()

	req := CreateUserRequest{
		Email:    "test@example.com",
		Password: "securePassword123",
		Username: "testuser",
	}

	expectedGoTrueUser := &types.AdminCreateUserResponse{
		User: types.User{
			ID:           userID,
			Email:        "test@example.com",
			UserMetadata: map[string]any{"username": 12345},
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		},
	}

	mockClient.On("AdminCreateUser", mock.Anything).Return(expectedGoTrueUser, nil)

	resp, err := createUser(mockClient, req)

	assert.NoError(t, err)
	assert.Equal(t, "", resp.Username)

	mockClient.AssertExpectations(t)
}

func TestResolveEmailByUsername_UsernameFound(t *testing.T) {
	mockStorage := storagemocks.NewMockStorage(t)

	body, _ := json.Marshal(map[string]interface{}{
		"email":    "admin",
		"password": "secret",
	})

	mockStorage.On("ListUserProfile", mock.MatchedBy(func(opt storage.ListOption) bool {
		return len(opt.Filters) == 1 &&
			opt.Filters[0].Column == "metadata->name" &&
			opt.Filters[0].Value == `"admin"`
	})).Return([]v1.UserProfile{
		{
			Spec: &v1.UserProfileSpec{Email: "admin@example.com"},
		},
	}, nil)

	result := resolveEmailByUsername(mockStorage, body)

	var resultBody map[string]interface{}
	err := json.Unmarshal(result, &resultBody)
	assert.NoError(t, err)
	assert.Equal(t, "admin@example.com", resultBody["email"])
	assert.Equal(t, "secret", resultBody["password"])
}

func TestResolveEmailByUsername_EmailSkipsLookup(t *testing.T) {
	mockStorage := storagemocks.NewMockStorage(t)

	body, _ := json.Marshal(map[string]interface{}{
		"email":    "admin@example.com",
		"password": "secret",
	})

	result := resolveEmailByUsername(mockStorage, body)

	assert.Equal(t, body, result)
	mockStorage.AssertNotCalled(t, "ListUserProfile", mock.Anything)
}

func TestResolveEmailByUsername_UsernameNotFound(t *testing.T) {
	mockStorage := storagemocks.NewMockStorage(t)

	body, _ := json.Marshal(map[string]interface{}{
		"email":    "nonexistent",
		"password": "secret",
	})

	mockStorage.On("ListUserProfile", mock.Anything).Return([]v1.UserProfile{}, nil)

	result := resolveEmailByUsername(mockStorage, body)

	var resultBody map[string]interface{}
	err := json.Unmarshal(result, &resultBody)
	assert.NoError(t, err)
	assert.Equal(t, "nonexistent", resultBody["email"])
}

func TestResolveEmailByUsername_InvalidJSON(t *testing.T) {
	mockStorage := storagemocks.NewMockStorage(t)

	body := []byte("not json")

	result := resolveEmailByUsername(mockStorage, body)
	assert.Equal(t, body, result)
}

func TestResolveEmailByUsername_StorageError(t *testing.T) {
	mockStorage := storagemocks.NewMockStorage(t)

	body, _ := json.Marshal(map[string]interface{}{
		"email":    "admin",
		"password": "secret",
	})

	mockStorage.On("ListUserProfile", mock.Anything).Return(nil, errors.New("db error"))

	result := resolveEmailByUsername(mockStorage, body)

	var resultBody map[string]interface{}
	err := json.Unmarshal(result, &resultBody)
	assert.NoError(t, err)
	assert.Equal(t, "admin", resultBody["email"])
}

// The name of an external user is not resolved to its profile email (the
// directory email), which a local user may own: the login then fails as for an
// unknown name.
func TestResolveEmailByUsername_ExternalUserNotResolved(t *testing.T) {
	mockStorage := storagemocks.NewMockStorage(t)

	body, _ := json.Marshal(map[string]interface{}{
		"email":    "alice",
		"password": "secret",
	})

	mockStorage.On("ListUserProfile", mock.Anything).Return([]v1.UserProfile{
		{
			Metadata: &v1.Metadata{Name: "alice", Labels: map[string]string{"neutree.ai/identity-source": "ldap"}},
			Spec:     &v1.UserProfileSpec{Email: "alice@example.org"},
		},
	}, nil)

	result := resolveEmailByUsername(mockStorage, body)

	assert.Equal(t, body, result)
}

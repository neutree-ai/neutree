package command_runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	commandmocks "github.com/neutree-ai/neutree/pkg/command/mocks"
)

var (
	testSSHPrivateKey = "test_private_key"
	testSSHUser       = "test_user"
	testSSHIP         = "127.0.0.1"
	testNode          = "node1"
	testCommand       = "echo hello"
	testEnvVars       = map[string]interface{}{"ENV1": "value1", "ENV2": "value2"}
	testPortForward   = []string{"8080:localhost:8080"}

	testSSHBaseOptions = []string{
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "KexAlgorithms=-diffie-hellman-group1-sha1,diffie-hellman-group14-sha1,diffie-hellman-group-exchange-sha1",
		"-o", "HostKeyAlgorithms=-ssh-rsa,ssh-dss",
		"-o", "PubkeyAcceptedAlgorithms=-ssh-rsa,ssh-dss",
		"-o", "LogLevel=ERROR",
		"-o", "IdentitiesOnly=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
	}
	testSSHOptions = expectedSSHArgs(testSSHPrivateKey)
)

func expectedSSHArgs(privateKey string) []string {
	args := append([]string{"-T"}, testSSHBaseOptions...)
	return append(args, "-i", privateKey, fmt.Sprintf("%s@%s", testSSHUser, testSSHIP))
}

func newSSHCommandRunner(exector *commandmocks.MockExecutor) *SSHCommandRunner {
	return NewSSHCommandRunner(testNode, testSSHIP, v1.Auth{
		SSHPrivateKey: testSSHPrivateKey,
		SSHUser:       testSSHUser,
	}, "", exector.Execute)
}

func TestNewSSHCommandRunner(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	assert.Equal(t, "node1", runner.nodeID)
	assert.Equal(t, "test_private_key", runner.sshPrivateKey)
	assert.Equal(t, "test_user", runner.sshUser)
	assert.Equal(t, "127.0.0.1", runner.sshIP)
}

func TestSSHCommandRunner_Run_Success(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	sshOptionsWithCommand := append(testSSHOptions, testCommand)
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Equal(t, "-T", cmd[0])
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", sshOptionsWithCommand).Return([]byte("success"), nil)

	output, err := runner.Run(context.Background(), testCommand, false, nil, true, nil, "", false)

	assert.NoError(t, err)
	assert.Equal(t, "success", output)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_WithError(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)
	executeErr := errors.New("ssh failed: with error")

	sshOptionsWithCommand := append(testSSHOptions, testCommand)
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", sshOptionsWithCommand).Return([]byte("partial stdout"), executeErr)

	output, err := runner.Run(context.Background(), testCommand, false, nil, true, nil, "", false)

	assert.Error(t, err)
	assert.EqualError(t, err, "SSH command failed: "+executeErr.Error())
	assert.ErrorIs(t, err, executeErr)
	assert.NotErrorIs(t, err, ErrConnectionFailed)
	assert.Empty(t, output)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_ExitOnFail(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)
	executeErr := errors.New("ssh failed: with error")

	sshOptionsWithCommand := append(testSSHOptions, testCommand)
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", sshOptionsWithCommand).Return([]byte("partial stdout"), executeErr)

	output, err := runner.Run(context.Background(), testCommand, true, nil, true, nil, "", false)

	assert.Error(t, err)
	assert.EqualError(t, err, "command failed: "+executeErr.Error())
	assert.ErrorIs(t, err, executeErr)
	assert.NotErrorIs(t, err, ErrConnectionFailed)
	assert.Empty(t, output)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_ShutdownAfterRun(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	sshOptionsWithShutdown := append(testSSHOptions, testCommand+"; sudo shutdown -h now")
	mockExec.On("Execute", mock.Anything, "ssh", sshOptionsWithShutdown).Return([]byte("success"), nil)

	_, err := runner.Run(context.Background(), testCommand, false, nil, false, nil, "", true)

	assert.NoError(t, err)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_WithPortForward(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	expectedArgs := append([]string{"ssh", "-T", "-L", "8080:localhost:8080"}, testSSHOptions[1:]...)
	expectedArgs = append(expectedArgs, testCommand)
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", expectedArgs[1:]).Return([]byte("success"), nil)

	_, err := runner.Run(context.Background(), testCommand, false, testPortForward, false, nil, "", false)
	assert.NoError(t, err)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_WithEnvironmentVariables(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "export ENV1=value1;")
		assert.Contains(t, strings.Join(cmd, " "), "export ENV2=value2;")
	}).Return([]byte("success"), nil)

	_, err := runner.Run(context.Background(), testCommand, false, nil, false, testEnvVars, "", false)
	assert.NoError(t, err)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_EmptyCommand(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	expectedCmd := "while true; do sleep 86400; done"
	expectedArgs := append(testSSHOptions, expectedCmd)
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", expectedArgs).Return([]byte("success"), nil)

	_, err := runner.Run(context.Background(), "", false, nil, false, nil, "", false)
	assert.NoError(t, err)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_WithSSHOptionsOverride(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	overrideKey := "override_key"
	expectedArgs := append(expectedSSHArgs(overrideKey), testCommand)
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", expectedArgs).Return([]byte("success"), nil)

	_, err := runner.Run(context.Background(), testCommand, false, nil, false, nil, overrideKey, false)
	assert.NoError(t, err)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_getSSHOptions_NoControlPath(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := NewSSHCommandRunner(testNode, testSSHIP, v1.Auth{
		SSHPrivateKey: testSSHPrivateKey,
		SSHUser:       testSSHUser,
	}, "", mockExec.Execute) // Empty cluster name will result in empty control path

	options := runner.getSSHOptions("")
	assert.NotContains(t, options, "ControlMaster=auto")
	assert.NotContains(t, options, "ControlPath")
	assert.NotContains(t, options, "ControlPersist=10s")
}

func TestSSHCommandRunner_getSSHOptions_WithControlPath(t *testing.T) {
	controlPath := "/tmp/neutree-test-mux"
	runner := NewSSHCommandRunner(testNode, testSSHIP, v1.Auth{
		SSHPrivateKey: testSSHPrivateKey,
		SSHUser:       testSSHUser,
	}, controlPath, nil)

	options := runner.getSSHOptions("")
	assert.Contains(t, options, "ControlMaster=auto")
	assert.Contains(t, options, "ControlPath="+controlPath+"/%C")
	assert.Contains(t, options, "ControlPersist="+SSHControlPersist)
}

func TestSSHCommandRunner_CloseControlMaster(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	controlPath := "/tmp/neutree-test-mux"
	runner := NewSSHCommandRunner(testNode, testSSHIP, v1.Auth{
		SSHPrivateKey: testSSHPrivateKey,
		SSHUser:       testSSHUser,
	}, controlPath, mockExec.Execute)

	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "-O")
		assert.Contains(t, strings.Join(cmd, " "), "exit")
		assert.Contains(t, strings.Join(cmd, " "), "ControlPath="+controlPath+"/%C")
	}).Return([]byte(""), nil).Once()

	err := runner.CloseControlMaster(context.Background())
	assert.NoError(t, err)
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_CloseControlMaster_NoControlPath(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := NewSSHCommandRunner(testNode, testSSHIP, v1.Auth{
		SSHPrivateKey: testSSHPrivateKey,
		SSHUser:       testSSHUser,
	}, "", mockExec.Execute)

	err := runner.CloseControlMaster(context.Background())
	assert.NoError(t, err)
	mockExec.AssertNotCalled(t, "Execute", mock.Anything, "ssh", mock.Anything)
}

func TestSSHCommandRunner_CheckConnection_PreservesUnderlyingErrorAsConnectionFailed(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	underlying := errors.New("exit status 255: ssh: connect to host 127.0.0.1 port 22: Connection refused")
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte(""), underlying).Once()

	_, err := runner.Run(context.Background(), testCommand, false, nil, true, nil, "", false)

	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrConnectionFailed),
		"errors.Is must report ErrConnectionFailed; got %v", err)
	assert.True(t, errors.Is(err, underlying),
		"errors.Is must preserve the original precheck error; got %v", err)
	assert.Contains(t, err.Error(), "ssh connection failed",
		"message should preserve the stable connection-failure substring used by e2e and operators")
	assert.Contains(t, err.Error(), "ssh connection failed to node",
		"message should identify the precheck phase")
	assert.NotContains(t, err.Error(), "node 127.0.0.1 connection failed",
		"message should not repeat the sentinel wording in the user-facing sentence")
	assert.Contains(t, err.Error(), testSSHIP,
		"message should include the target IP %q", testSSHIP)
	assert.Contains(t, err.Error(), "Connection refused",
		"message should preserve the underlying SSH stderr token")
	assert.Contains(t, err.Error(), "hint:",
		"message should include the static-cluster troubleshooting hint section")
	assert.Contains(t, err.Error(), "physical server",
		"hint should mention the physical-server IP guidance")
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_CheckConnection_PreservesExecutorErrorAsConnectionFailureDetail(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte(""), errors.New("exit status 255: ssh: connect to host 127.0.0.1 port 22: Connection refused")).Once()

	_, err := runner.Run(context.Background(), testCommand, false, nil, true, nil, "", false)

	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrConnectionFailed),
		"errors.Is must report ErrConnectionFailed; got %v", err)
	assert.Contains(t, err.Error(), "exit status 255",
		"message should preserve the process exit status")
	assert.Contains(t, err.Error(), "Connection refused",
		"message should preserve SSH stderr included in the executor error")
	assert.Contains(t, err.Error(), "hint:",
		"message should include the static-cluster troubleshooting hint section")
	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_CheckConnection_AddsConnectTimeout(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	var precheckArgs []string
	var mainArgs []string

	// First call = precheck (uptime). Capture its argv.
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime",
			"first call must be the precheck (uptime)")
		precheckArgs = append([]string{}, cmd...)
	}).Return([]byte("ok"), nil).Once()

	// Second call = main command. Capture its argv.
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), testCommand,
			"second call must be the main command")
		mainArgs = append([]string{}, cmd...)
	}).Return([]byte("success"), nil).Once()

	_, err := runner.Run(context.Background(), testCommand, false, nil, true, nil, "", false)
	assert.NoError(t, err)

	// Precheck argv MUST include ConnectTimeout=10.
	preStr := strings.Join(precheckArgs, " ")
	assert.Contains(t, preStr, "-o ConnectTimeout=10",
		"precheck argv must carry ConnectTimeout=10; got %q", preStr)

	// And it must appear BEFORE the user@host element (SSH only honors options
	// listed before the destination).
	hostElement := fmt.Sprintf("%s@%s", testSSHUser, testSSHIP)
	hostIdx := -1
	timeoutIdx := -1
	for i, tok := range precheckArgs {
		if tok == hostElement {
			hostIdx = i
		}
		if tok == "ConnectTimeout=10" {
			timeoutIdx = i
		}
	}
	assert.GreaterOrEqual(t, hostIdx, 0, "user@host element must be present")
	assert.GreaterOrEqual(t, timeoutIdx, 0, "ConnectTimeout token must be present")
	assert.Less(t, timeoutIdx, hostIdx,
		"ConnectTimeout must precede user@host (got timeout@%d, host@%d)", timeoutIdx, hostIdx)

	// Main command argv MUST NOT carry ConnectTimeout — isolation assertion
	// (Reviewer requested keeping the option out of getSSHOptions).
	mainStr := strings.Join(mainArgs, " ")
	assert.NotContains(t, mainStr, "ConnectTimeout=10",
		"main command argv must not carry the precheck-only ConnectTimeout; got %q", mainStr)

	mockExec.AssertExpectations(t)
}

func TestSSHCommandRunner_Run_WithOutputDisabled(t *testing.T) {
	mockExec := new(commandmocks.MockExecutor)
	runner := newSSHCommandRunner(mockExec)

	sshOptionsWithCommand := append(testSSHOptions, testCommand)
	mockExec.On("Execute", mock.Anything, "ssh", mock.Anything).Run(func(args mock.Arguments) {
		cmd := args.Get(2).([]string)
		assert.Contains(t, strings.Join(cmd, " "), "uptime")
	}).Return([]byte("success"), nil).Once()
	mockExec.On("Execute", mock.Anything, "ssh", sshOptionsWithCommand).Return([]byte("output should be ignored"), nil)

	output, err := runner.Run(context.Background(), testCommand, false, nil, false, nil, "", false)
	assert.NoError(t, err)
	assert.Equal(t, "", output)
	mockExec.AssertExpectations(t)
}

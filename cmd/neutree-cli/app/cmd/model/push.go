package model

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/schollz/progressbar/v3"
	"github.com/spf13/cobra"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/cmd/global"
	cliModel "github.com/neutree-ai/neutree/internal/cli/model"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
	"github.com/neutree-ai/neutree/pkg/client"
)

func NewPushCmd() *cobra.Command {
	var modelName string
	var version string
	var description string
	var labelsFlag []string
	var localNFSPath string
	var skipLocalNFSMountCheck bool
	var force bool

	cmd := &cobra.Command{
		Use:          "push [local_model_path]",
		Short:        "Push a model to the registry",
		Long:         `Push a local model to the registry with specified metadata`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			modelPath := args[0]

			// Check if file or directory exists
			info, err := os.Stat(modelPath)
			if err != nil {
				return fmt.Errorf("model path %s does not exist", modelPath)
			}

			// If model name is not specified, use directory name
			if modelName == "" {
				modelName = filepath.Base(modelPath)
			}

			if err := v1.ValidateModelName(modelName); err != nil {
				return fmt.Errorf("invalid model name: %w", err)
			}

			if version != "" {
				if err := v1.ValidateModelVersion(version); err != nil {
					return fmt.Errorf("invalid model version: %w", err)
				}
			}

			// Auto‑generate version if not provided
			if version == "" {
				v, err := bentoml.GenerateVersion()
				if err != nil {
					return fmt.Errorf("failed to generate version: %w", err)
				}

				version = *v
			}

			// Parse labels
			labels := make(map[string]string)
			for _, label := range labelsFlag {
				key, value, err := parseLabel(label)
				if err != nil {
					return err
				}
				labels[key] = value
			}

			clientOptions := []client.ClientOption{
				client.WithAPIKey(global.APIKey),
				client.WithTimeout(0),
			}

			if global.Insecure {
				clientOptions = append(clientOptions, client.WithInsecureSkipVerify())
			}

			// Create client
			c := client.NewClient(global.ServerURL, clientOptions...)
			modelRegistry, err := c.ModelRegistries.Get(workspace, registry) // Ensure registry exists
			if err != nil {
				return fmt.Errorf("failed to get model registry %s: %w", registry, err)
			}

			// Ask what kind of registry this is before archiving anything: a
			// registry that cannot take a push refuses it either way, and doing so
			// here costs the user nothing instead of an archive and an upload.
			if err := cliModel.ValidateWritableRegistry(modelRegistry, registry, cliModel.ModelWritePush); err != nil {
				return err
			}

			// If modelPath is a directory, tar‑gz it into a temp *.bentomodel
			if info.IsDir() {
				// Calculate directory size for progress bar
				totalSize, _, err := calculateDirectorySize(modelPath)
				if err != nil {
					return fmt.Errorf("failed to calculate directory size: %w", err)
				}

				// Add some buffer for YAML file modifications and compression overhead
				totalSize += 100 * 1024

				// Create progress bar for archive
				archiveBar := progressbar.DefaultBytes(totalSize, "Creating archive")

				archivePath, err := bentoml.CreateArchiveWithProgress(modelPath, modelName, version, archiveBar)
				if err != nil {
					return fmt.Errorf("failed to create archive: %w", err)
				}

				modelPath = archivePath
				defer os.Remove(archivePath)
			}

			if localNFSPath != "" {
				options := cliModel.DirectPushValidationOptions{
					SkipMountCheck: skipLocalNFSMountCheck,
				}
				if err := cliModel.ValidateDirectPushTarget(modelRegistry, localNFSPath, options); err != nil {
					return err
				}
				if skipLocalNFSMountCheck {
					fmt.Fprintln(cmd.ErrOrStderr(),
						"\nWarning: skipped local NFS mount check; ensure --local-nfs-path points "+
							"to the model registry export root, or inference nodes may not see the model.")
				}

				if err := refuseReplacingInUse(c, force, modelName, version); err != nil {
					return err
				}

				importBar, err := newLocalNFSImportProgressBar(modelPath)
				if err != nil {
					return err
				}

				if err := cliModel.ImportArchiveToLocalNFS(localNFSPath, modelPath, modelName, version, force, importBar); err != nil {
					return err
				}

				modelVersion, err := cliModel.ReadImportedModelVersion(localNFSPath, modelName, version)
				if err != nil {
					return err
				}

				if err := c.Models.FinalizePush(workspace, registry, modelName, modelVersion); err != nil {
					return fmt.Errorf("failed to finalize direct model push: %w", err)
				}

				fmt.Println("Model pushed successfully!")

				return nil
			}

			// Get file size for progress bar
			fileInfo, err := os.Stat(modelPath)
			if err != nil {
				return fmt.Errorf("failed to get model file info: %w", err)
			}

			// Upload with progress
			uploadBar := progressbar.DefaultBytes(fileInfo.Size(), "Uploading model")
			importProgressReader, err := c.Models.PushWithProgress(workspace, registry, modelPath, modelName, version, description, labels, force, uploadBar)
			if err != nil {
				return fmt.Errorf("failed to push model: %w", err)
			}

			// Close the reader when done
			if closer, ok := importProgressReader.(io.Closer); ok {
				defer closer.Close()
			}

			fmt.Println("Importing model...")

			body, err := io.ReadAll(importProgressReader)
			if err != nil {
				return fmt.Errorf("error reading import response: %w", err)
			}

			if strings.Contains(string(body), "Error:") {
				return fmt.Errorf("import failed: %s", strings.TrimSpace(string(body)))
			}

			fmt.Println("Model pushed successfully!")
			return nil
		},
	}

	cmd.Flags().StringVarP(&modelName, "name", "n", "", "Name of the model (default: directory name)")
	cmd.Flags().StringVarP(&version, "version", "v", "", "Version of the model, (default: auto‑generated)")
	cmd.Flags().StringVarP(&description, "description", "d", "", "Description of the model")
	cmd.Flags().StringSliceVarP(&labelsFlag, "label", "l", nil, "Labels in the format key=value")
	cmd.Flags().StringVar(&localNFSPath, "local-nfs-path", "", "Path to a pre-mounted NFS ModelRegistry root for direct local import")
	cmd.Flags().BoolVar(&force, "force", false,
		"Replace the version if it already exists; refused while an endpoint uses it")
	cmd.Flags().BoolVar(&skipLocalNFSMountCheck, "skip-local-nfs-mount-check", false,
		"Skip NFS mount/source validation for --local-nfs-path when running on the NFS server export path")

	if err := cmd.MarkFlagRequired("name"); err != nil {
		panic(fmt.Sprintf("Failed to mark flag 'name' as required: %v", err))
	}

	return cmd
}

// refuseReplacingInUse applies, for a forced direct push that writes the store
// itself, the in-use check the server applies to forced uploads.
func refuseReplacingInUse(c *client.Client, force bool, modelName, version string) error {
	if !force {
		return nil
	}

	users, err := c.Models.EndpointsUsing(workspace, registry, strings.ToLower(modelName), strings.ToLower(version))
	if err != nil {
		return fmt.Errorf("failed to check whether %s:%s is in use: %w", modelName, version, err)
	}

	if len(users) > 0 {
		return fmt.Errorf("model %s:%s is used by endpoint(s) %s and cannot be replaced",
			modelName, version, strings.Join(users, ", "))
	}

	return nil
}

func newLocalNFSImportProgressBar(modelPath string) (io.Writer, error) {
	fileInfo, err := os.Stat(modelPath)
	if err != nil {
		return nil, fmt.Errorf("failed to get model file info: %w", err)
	}

	return progressbar.DefaultBytes(fileInfo.Size(), "Importing model"), nil
}

// calculateDirectorySize calculates the total size of all files in a directory
func calculateDirectorySize(dir string) (int64, int, error) {
	var totalSize int64
	var fileCount int

	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if !info.IsDir() {
			totalSize += info.Size()
			fileCount++
		}

		return nil
	})

	return totalSize, fileCount, err
}

// parseLabel parses a "key=value" format string into key-value pair
func parseLabel(label string) (string, string, error) {
	key, value, found := strings.Cut(label, "=")
	if !found {
		return "", "", fmt.Errorf("invalid label format for %s, expected key=value", label)
	}

	return key, value, nil
}

package providers

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/go-github/v62/github"
	"github.com/mona-actions/gh-migrate-packages/internal/utils"
	"github.com/spf13/viper"
	"go.uber.org/zap"
)

// RubyGemsProvider handles operations for Ruby Gem packages
type RubyGemsProvider struct {
	BaseProvider
}

// NewRubyGemsProvider creates a new instance of RubyGemsProvider
func NewRubyGemsProvider(logger *zap.Logger, packageType string) Provider {
	return &RubyGemsProvider{
		BaseProvider: NewBaseProvider(packageType, "", "", false),
	}
}

// Connect implements the Provider interface
// Currently a no-op for RubyGems
func (p *RubyGemsProvider) Connect(logger *zap.Logger) error {
	return nil
}

// FetchPackageFiles returns the expected filenames for a given package version
func (p *RubyGemsProvider) FetchPackageFiles(logger *zap.Logger, owner, repository, packageType, packageName, version string, metadata *github.PackageMetadata) ([]string, ResultState, error) {
	filenames := []string{
		fmt.Sprintf("%s-%s.gem", packageName, version),
	}
	return filenames, Success, nil
}

// Export implements the Provider interface by delegating to BaseProvider
func (p *RubyGemsProvider) Export(logger *zap.Logger, owner string, content interface{}) error {
	return p.BaseProvider.Export(logger, owner, content)
}

// Download retrieves a Ruby Gem package from the source registry
func (p *RubyGemsProvider) Download(logger *zap.Logger, owner, repository, packageType, packageName, version, filename string) (ResultState, error) {
	return p.downloadPackage(
		logger, owner, repository, packageType, packageName, version, filename, nil,
		// URL generator function
		func() (string, error) {
			return p.GetDownloadUrl(logger, owner, repository, packageName, version, filename)
		},
		// Download function
		func(downloadUrl, outputPath string) (ResultState, error) {
			if err := utils.DownloadFile(downloadUrl, outputPath, viper.GetString("GHMPKG_SOURCE_TOKEN")); err != nil {
				return Failed, err
			}
			return Success, nil
		},
	)
}

// addGitHubRepoMetadata adds or updates the github_repo metadata in a gemspec file
// This is how GitHub Packages links a gem to a specific repository
func (p *RubyGemsProvider) addGitHubRepoMetadata(filename, repoUrl string) error {
	content, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read gemspec file: %w", err)
	}

	contentStr := string(content)
	
	// Check if github_repo metadata already exists
	githubRepoPattern := regexp.MustCompile(`(["']github_repo["']\s*=>\s*["'])[^"']+["']`)
	if githubRepoPattern.MatchString(contentStr) {
		// Replace existing github_repo metadata
		contentStr = githubRepoPattern.ReplaceAllString(contentStr, fmt.Sprintf(`${1}%s"`, repoUrl))
	} else {
		// Look for existing metadata hash and add github_repo to it
		// Pattern to find: spec.metadata = { ... } or gem.metadata = { ... } or s.metadata = { ... }
		metadataHashPattern := regexp.MustCompile(`(\.metadata\s*=\s*\{)([^}]*)(\})`)
		if metadataHashPattern.MatchString(contentStr) {
			// Add github_repo to existing metadata hash
			contentStr = metadataHashPattern.ReplaceAllStringFunc(contentStr, func(match string) string {
				submatches := metadataHashPattern.FindStringSubmatch(match)
				if len(submatches) < 4 {
					return match
				}
				existingContent := strings.TrimSpace(submatches[2])
				if existingContent != "" && !strings.HasSuffix(existingContent, ",") {
					existingContent += ","
				}
				return fmt.Sprintf(`%s%s "github_repo" => "%s" %s`, submatches[1], existingContent, repoUrl, submatches[3])
			})
		} else {
			// Look for pattern: spec.metadata["key"] = "value" or spec.metadata ||= {}
			// If found, add a new line for github_repo
			metadataLinePattern := regexp.MustCompile(`(\s+)(\w+\.metadata\s*\[)`)
			if metadataLinePattern.MatchString(contentStr) {
				// Find the last metadata line and add after it
				lines := strings.Split(contentStr, "\n")
				var lastMetadataLineIdx int = -1
				var indent string
				var specVar string
				for i, line := range lines {
					if match := regexp.MustCompile(`(\s+)(\w+)\.metadata\s*\[`).FindStringSubmatch(line); match != nil {
						lastMetadataLineIdx = i
						indent = match[1]
						specVar = match[2]
					}
				}
				if lastMetadataLineIdx >= 0 {
					newLine := fmt.Sprintf(`%s%s.metadata["github_repo"] = "%s"`, indent, specVar, repoUrl)
					lines = append(lines[:lastMetadataLineIdx+1], append([]string{newLine}, lines[lastMetadataLineIdx+1:]...)...)
					contentStr = strings.Join(lines, "\n")
				}
			} else {
				// No metadata found, try to add it before the "end" statement
				// Find the gem specification variable name (spec, s, gem, etc.)
				specPattern := regexp.MustCompile(`Gem::Specification\.new\s*(?:do\s*\|\s*(\w+)\s*\|)?`)
				specMatch := specPattern.FindStringSubmatch(contentStr)
				specVar := "spec"
				if len(specMatch) > 1 && specMatch[1] != "" {
					specVar = specMatch[1]
				}
				
				// Find the last 'end' and insert before it
				endPattern := regexp.MustCompile(`(\n)(end\s*\n?)$`)
				if endPattern.MatchString(contentStr) {
					insertion := fmt.Sprintf("\n  %s.metadata[\"github_repo\"] = \"%s\"\n", specVar, repoUrl)
					contentStr = endPattern.ReplaceAllString(contentStr, insertion+"${1}${2}")
				}
			}
		}
	}

	if err := os.WriteFile(filename, []byte(contentStr), 0644); err != nil {
		return fmt.Errorf("failed to write gemspec file: %w", err)
	}

	return nil
}

func (p *RubyGemsProvider) Rename(logger *zap.Logger, repository, filename string) error {
	// Skip if source and target organizations are the same
	if p.CheckOrganizationsMatch(logger) {
		return nil
	}

	sourceOrg := viper.GetString("GHMPKG_SOURCE_ORGANIZATION")
	targetOrg := viper.GetString("GHMPKG_TARGET_ORGANIZATION")

	// Replace the organization name in the content
	sourceHostname := utils.ParseUrl(viper.GetString("GHMPKG_SOURCE_HOSTNAME"))
	targetHostname := utils.ParseUrl(viper.GetString("GHMPKG_TARGET_HOSTNAME"))
	sourceHostname.Path = path.Join(sourceHostname.Path, sourceOrg)
	targetHostname.Path = path.Join(targetHostname.Path, targetOrg)
	if err := utils.RenameFileOccurances(filename, sourceHostname.String(), targetHostname.String(), -1); err != nil {
		return err
	}
	if err := utils.RenameFileOccurances(filename, p.SourceRegistryUrl.String(), p.TargetRegistryUrl.String(), -1); err != nil {
		return err
	}

	// Replace repository URLs (e.g., github.com/source-org/repo -> github.com/target-org/repo)
	// This ensures the gem is linked to the correct repository in the target organization
	if repository != "" {
		sourceRepoUrl := fmt.Sprintf("github.com/%s/%s", sourceOrg, repository)
		targetRepoUrl := fmt.Sprintf("github.com/%s/%s", targetOrg, repository)
		if err := utils.RenameFileOccurances(filename, sourceRepoUrl, targetRepoUrl, -1); err != nil {
			return err
		}
	}

	// Add or update github_repo metadata to link the gem to the repository
	// GitHub Packages uses this metadata field to associate the gem with a repository
	if repository != "" {
		targetRepoMetadata := fmt.Sprintf("ssh://github.com/%s/%s", targetOrg, repository)
		if err := p.addGitHubRepoMetadata(filename, targetRepoMetadata); err != nil {
			return err
		}
	}

	return nil
}

// ensureGemCredentials sets up the necessary credentials for gem operations
func (p *RubyGemsProvider) ensureGemCredentials(logger *zap.Logger) error {
	// Check if credentials file exists
	homeDir, err := os.UserHomeDir()
	if err != nil {
		logger.Error("failed to get home directory", zap.Error(err))
		return err
	}

	credentialsDir := filepath.Join(homeDir, ".gem")
	if err := os.MkdirAll(credentialsDir, 0700); err != nil {
		logger.Error("failed to create credentials directory", zap.Error(err))
		return err
	}

	// Create or update credentials file
	credentialsFile := filepath.Join(credentialsDir, "credentials")
	content := fmt.Sprintf("---\n:github: %s\n", viper.GetString("GHMPKG_TARGET_TOKEN"))

	if err := os.WriteFile(credentialsFile, []byte(content), 0600); err != nil {
		logger.Error("failed to write credentials file", zap.Error(err))
		return err
	}

	return nil
}

// push publishes a gem to the target registry
func (p *RubyGemsProvider) push(owner, dir, gemFile string) error {
	// Ensure gem credentials are set up
	if err := p.ensureGemCredentials(nil); err != nil {
		return fmt.Errorf("failed to setup gem credentials: %w", err)
	}
	// Run gem publish
	pushUrl := *p.TargetRegistryUrl
	pushUrl.Path = path.Join(pushUrl.Path, owner)

	pushCmd := exec.Command("gem", "push", "--key", "github", "--host", pushUrl.String(), gemFile)
	pushCmd.Dir = dir
	pushCmd.Env = append(os.Environ(), "HTTPS_PROXY=", "GITHUB_TOKEN="+viper.GetString("GHMPKG_TARGET_TOKEN"))

	// Capture output to gemlog file
	pushLogFile, err := os.Create(filepath.Join(pushCmd.Dir, "gempush.log"))
	if err != nil {
		return fmt.Errorf("failed to create log file: %w", err)
	}
	defer pushLogFile.Close()

	pushCmd.Stdout = pushLogFile
	pushCmd.Stderr = pushLogFile

	if err := pushCmd.Run(); err != nil {
		return fmt.Errorf("failed to publish package: %w", err)
	}
	return nil
}

// Upload processes and publishes a Ruby Gem to the target registry
func (p *RubyGemsProvider) Upload(logger *zap.Logger, owner, repository, packageType, packageName, version, filename string) (ResultState, error) {
	return p.uploadPackage(
		logger, owner, repository, packageType, packageName, version, filename,
		func() (string, error) {
			return p.GetUploadUrl(logger, owner, repository, packageName, version, filename)
		},
		func(uploadUrl, packageDir string) (ResultState, error) {
			// Extract the gem file - use just filename since cmd.Dir is set to packageDir
			cmd := exec.Command("gem", "unpack", filename)
			cmd.Dir = packageDir
			
			// Capture stderr for better error messages
			var stderr strings.Builder
			cmd.Stderr = &stderr
			
			if err := cmd.Run(); err != nil {
				return Failed, fmt.Errorf("failed to extract package (dir: %s, file: %s): %w, stderr: %s", packageDir, filename, err, stderr.String())
			}

			gemBasename := strings.TrimSuffix(filename, ".gem")
			gemUnpackedDir := filepath.Join(packageDir, gemBasename)
			possibleGemFiles := []string{
				gemBasename,
				packageName,
			}
			for _, possibleGemFile := range possibleGemFiles {
				var gemSpecFileName = fmt.Sprintf("%s.gemspec", possibleGemFile)
				gemspecFile := filepath.Join(gemUnpackedDir, gemSpecFileName)

				if !utils.FileExists(gemspecFile) {
					logger.Warn("Gemspec file not found", zap.String("gemFile", gemspecFile))
					continue
				}

				if err := p.Rename(logger, repository, gemspecFile); err != nil {
					return Failed, fmt.Errorf("failed to rename gemspec: %w", err)
				}

				// Run gem publish
				buildCmd := exec.Command("gem", "build", gemSpecFileName)
				buildCmd.Dir = gemUnpackedDir

				// Capture output to gemlog file
				buildLogFile, err := os.Create(filepath.Join(packageDir, "gembuild.log"))
				if err != nil {
					return Failed, fmt.Errorf("failed to create log file: %w", err)
				}
				defer buildLogFile.Close()

				buildCmd.Stdout = buildLogFile
				buildCmd.Stderr = buildLogFile

				if err := buildCmd.Run(); err != nil {
					return Failed, fmt.Errorf("failed to build package: %w", err)
				}

if err = p.push(owner, gemUnpackedDir, fmt.Sprintf("%s-%s.gem", packageName, version)); err != nil {
					logger.Error("Failed to push package", zap.Error(err))
					return Failed, err
				}

				return Success, nil
			}

			// Gemspec not found in unpacked directory, extract it from the gem file itself
			logger.Info("Gemspec file not found in unpacked directory, extracting from gem file")
			
			// Extract gemspec from the gem file using gem specification command
			gemFilePath := filepath.Join(packageDir, filename)
			gemspecFileName := fmt.Sprintf("%s.gemspec", packageName)
			gemspecPath := filepath.Join(gemUnpackedDir, gemspecFileName)
			
			specCmd := exec.Command("gem", "specification", gemFilePath, "--ruby")
			specOutput, err := specCmd.Output()
			if err != nil {
				logger.Error("Failed to extract gemspec from gem file", zap.Error(err))
				// Fall back to pushing what was downloaded without modification
				logger.Warn("Falling back to pushing original gem file", zap.String("filename", filename))
				if err := p.push(owner, packageDir, filename); err != nil {
					return Failed, err
				}
				return Success, nil
			}
			
			// Write the extracted gemspec to a file
			if err := os.WriteFile(gemspecPath, specOutput, 0644); err != nil {
				return Failed, fmt.Errorf("failed to write extracted gemspec: %w", err)
			}
			
			// Rename/modify the gemspec
			if err := p.Rename(logger, repository, gemspecPath); err != nil {
				return Failed, fmt.Errorf("failed to rename gemspec: %w", err)
			}
			
			// Build the gem from the extracted gemspec
			buildCmd := exec.Command("gem", "build", gemspecFileName)
			buildCmd.Dir = gemUnpackedDir
			
			buildLogFile, err := os.Create(filepath.Join(packageDir, "gembuild.log"))
			if err != nil {
				return Failed, fmt.Errorf("failed to create log file: %w", err)
			}
			defer buildLogFile.Close()
			
			buildCmd.Stdout = buildLogFile
			buildCmd.Stderr = buildLogFile
			
			if err := buildCmd.Run(); err != nil {
				// Log the build error and fall back to pushing original
				logger.Error("Failed to build gem from extracted gemspec", zap.Error(err))
				logger.Warn("Falling back to pushing original gem file", zap.String("filename", filename))
				if err := p.push(owner, packageDir, filename); err != nil {
					return Failed, err
				}
				return Success, nil
			}
			
			// Push the rebuilt gem
			if err = p.push(owner, gemUnpackedDir, fmt.Sprintf("%s-%s.gem", packageName, version)); err != nil {
				logger.Error("Failed to push rebuilt package", zap.Error(err))
				return Failed, err
			}

			return Success, nil
		},
	)
}

// GetDownloadUrl generates the URL for downloading a gem from the source registry
func (p *RubyGemsProvider) GetDownloadUrl(logger *zap.Logger, owner, repository, packageName, version, filename string) (string, error) {
	downloadUrl := *p.SourceRegistryUrl
	downloadUrl.Path = path.Join(downloadUrl.Path, owner, "gems", filename)
	return downloadUrl.String(), nil
}

// GetUploadUrl generates the URL for uploading a gem to the target registry
func (p *RubyGemsProvider) GetUploadUrl(logger *zap.Logger, owner, repository, packageName, version string, filename string) (string, error) {
	uploadUrl := *p.TargetRegistryUrl
	uploadUrl.Path = path.Join(uploadUrl.Path, owner)
	return uploadUrl.String(), nil
}

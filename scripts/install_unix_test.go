//go:build !windows

package scripts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func installerArchive(t *testing.T, members map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressed)
	for name, content := range members {
		require.NoError(t, archive.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}))
		_, err := archive.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, archive.Close())
	require.NoError(t, compressed.Close())
	return buffer.Bytes()
}

func installerDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// Exercise the repository script itself with real curl, tar, checksum and file
// operations. Only the release server is replaced by a disposable HTTP fixture.
func TestLinuxInstallerPublishesVerifiedHelperBeforeMain(t *testing.T) {
	for _, scenario := range []string{"success", "missing helper", "missing main", "corrupt archive", "checksum unavailable", "helper destination blocked"} {
		t.Run(scenario, func(t *testing.T) {
			assertChecks := assert.New(t)
			requireChecks := require.New(t)
			installDir := t.TempDir()
			mainPath := filepath.Join(installDir, "msgvault")
			requireChecks.NoError(os.WriteFile(mainPath, []byte("old main"), 0o755))
			oldHelper := filepath.Join(installDir, "msgvault-codex-bridge")
			requireChecks.NoError(os.WriteFile(oldHelper, []byte("old helper"), 0o755))
			members := map[string]string{"msgvault": "new main", "msgvault-codex-bridge": "new helper"}
			if scenario == "missing helper" {
				delete(members, "msgvault-codex-bridge")
			}
			if scenario == "missing main" {
				delete(members, "msgvault")
			}
			archive := installerArchive(t, members)
			const tag = "v0.23.0-usl.1"
			const asset = "msgvault_0.23.0-usl.1_linux_amd64.tar.gz"
			const releases = "/unstaticlabs/msgvault/releases"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case releases + "/latest":
					http.Redirect(w, r, releases+"/tag/"+tag, http.StatusFound)
				case releases + "/tag/" + tag:
					w.WriteHeader(http.StatusOK)
				case releases + "/download/" + tag + "/" + asset:
					body := append([]byte(nil), archive...)
					if scenario == "corrupt archive" {
						body[len(body)-1] ^= 1
					}
					_, _ = w.Write(body)
				case releases + "/download/" + tag + "/SHA256SUMS":
					if scenario == "checksum unavailable" {
						http.NotFound(w, r)
						return
					}
					_, _ = fmt.Fprintf(w, "%s  %s\n", installerDigest(archive), asset)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			helperPath := filepath.Join(installDir, "msgvault-codex-bridge."+installerDigest([]byte("new helper")))
			if scenario == "helper destination blocked" {
				requireChecks.NoError(os.Mkdir(helperPath, 0o755))
			}
			script, err := filepath.Abs("install.sh")
			requireChecks.NoError(err)
			run := func() ([]byte, error) {
				command := exec.CommandContext(t.Context(), "bash", "-c",
					`source "$1"; GITHUB_BASE_URL="$2"; install_from_release linux amd64 "$3"`,
					"installer-fixture", script, server.URL, installDir)
				command.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
				return command.CombinedOutput()
			}
			output, err := run()
			if scenario == "success" {
				requireChecks.NoError(err, "%s", output)
				main, readErr := os.ReadFile(mainPath)
				requireChecks.NoError(readErr)
				assertChecks.Equal("new main", string(main))
				helper, readErr := os.ReadFile(helperPath)
				requireChecks.NoError(readErr)
				assertChecks.Equal("new helper", string(helper))
				older := filepath.Join(installDir, "msgvault-codex-bridge."+strings.Repeat("a", 64))
				requireChecks.NoError(os.WriteFile(older, []byte("older helper"), 0o755))
				output, err = run()
				requireChecks.NoError(err, "%s", output)
				retained, readErr := os.ReadFile(older)
				requireChecks.NoError(readErr)
				assertChecks.Equal("older helper", string(retained))
			} else {
				requireChecks.Error(err, "%s", output)
				main, readErr := os.ReadFile(mainPath)
				requireChecks.NoError(readErr)
				assertChecks.Equal("old main", string(main))
			}
			plainHelper, readErr := os.ReadFile(oldHelper)
			requireChecks.NoError(readErr)
			assertChecks.Equal("old helper", string(plainHelper))
		})
	}
}

func TestInstallPath(t *testing.T) {
	req := require.New(t)
	script, err := filepath.Abs("install.sh")
	req.NoError(err)
	_, err = os.ReadFile(script) // Include the child script in Go's test cache inputs.
	req.NoError(err)
	bash, err := exec.LookPath("bash")
	req.NoError(err)
	fixture := t.TempDir()
	transport := filepath.Join(fixture, "transport")
	req.NoError(os.Mkdir(transport, 0o700))
	tools := filepath.Join(fixture, "tools")
	req.NoError(os.Mkdir(tools, 0o700))
	// The shell probes also read system login profiles that use these tools.
	for name := range strings.FieldsSeq("uname mkdir mktemp tar gzip mv chmod grep dirname rm cp id run-parts tr awk cut sha256sum shasum") {
		path, err := exec.LookPath(name)
		if err == nil {
			req.NoError(os.Symlink(path, filepath.Join(tools, name)))
		}
	}
	req.NoError(os.WriteFile(filepath.Join(fixture, "msgvault"), []byte("#!/bin/sh\nprintf 'installed sentinel\\n'\n"), 0o700))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	archive := filepath.Join(fixture, "release.tar.gz")
	// The Linux installer requires the matching helper and a checksum entry.
	req.NoError(os.WriteFile(filepath.Join(fixture, "msgvault-codex-bridge"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	output, err := exec.CommandContext(ctx, "tar", "-czf", archive, "-C", fixture, "msgvault", "msgvault-codex-bridge").CombinedOutput()
	req.NoError(err, string(output))
	archiveBytes, err := os.ReadFile(archive)
	req.NoError(err)
	var sums strings.Builder
	for _, platform := range []string{"linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"} {
		_, _ = fmt.Fprintf(&sums, "%s  msgvault_1.0.0_%s.tar.gz\n", installerDigest(archiveBytes), platform)
	}
	req.NoError(os.WriteFile(filepath.Join(fixture, "SHA256SUMS"), []byte(sums.String()), 0o600))
	req.NoError(os.WriteFile(filepath.Join(transport, "curl"), []byte(`#!/bin/sh
case "$1:$2" in
    -fsSLI:-o) [ "$6" = https://github.com/unstaticlabs/msgvault/releases/latest ] || exit 1
        printf https://github.com/unstaticlabs/msgvault/releases/tag/v1.0.0 ;;
    -fsSL:https://github.com/unstaticlabs/msgvault/releases/download/v1.0.0/msgvault_1.0.0_*.tar.gz)
        cp "$FIXTURE/release.tar.gz" "$4" ;;
    -fsSL:https://github.com/unstaticlabs/msgvault/releases/download/v1.0.0/SHA256SUMS)
        cp "$FIXTURE/SHA256SUMS" "$4" ;;
    *) exit 1 ;;
esac
`), 0o700))
	for _, failure := range []string{"tar", "mv", "chmod", "directory", "not executable"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			dest := filepath.Join(home, "bin", "msgvault")
			const previous = "#!/bin/sh\nexit 0\n"
			if failure == "tar" || failure == "mv" {
				require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o700))
				require.NoError(t, os.WriteFile(dest, []byte(previous), 0o700))
			}
			switch failure {
			case "directory":
				require.NoError(t, os.MkdirAll(dest, 0o700))
			case "tar":
				require.NoError(t, os.WriteFile(filepath.Join(home, "tar"), []byte(`#!/bin/sh
printf partial > "$4/msgvault"
exit 1
`), 0o700))
			case "not executable":
				require.NoError(t, os.WriteFile(filepath.Join(home, "chmod"), []byte("#!/bin/sh\n\""+tools+"/chmod\" -x \"$2\"\n"), 0o700))
			default:
				require.NoError(t, os.WriteFile(filepath.Join(home, failure), []byte("#!/bin/sh\nexit 1\n"), 0o700))
			}
			cmd := exec.CommandContext(t.Context(), bash, script)
			cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "FIXTURE=" + fixture,
				"PATH=" + home + ":" + transport + ":" + tools, "MSGVAULT_INSTALL_DIR=" + filepath.Dir(dest)}
			out, err := cmd.CombinedOutput()
			require.Error(t, err, string(out))
			assert.NotContains(t, string(out), "Installed from GitHub release")
			if failure == "tar" {
				data, err := os.ReadFile(dest)
				require.NoError(t, err)
				assert.Equal(t, previous, string(data))
			}
			if failure == "directory" {
				assert.NoFileExists(t, filepath.Join(dest, "msgvault"))
			}
		})
	}
	for _, tc := range []struct {
		name, shell, optOut, pathEntry        string
		relative, loginProfile, exportZdotdir bool
	}{
		{name: "fresh with spaces", shell: "bash", relative: true},
		{name: "existing login", shell: "bash", loginProfile: true},
		{name: "opt out", shell: "bash", optOut: "1"},
		{name: "exact PATH", shell: "bash", pathEntry: "exact"},
		{name: "sibling PATH", shell: "bash", pathEntry: "sibling"},
		{name: "zsh redirects directory", shell: "zsh", exportZdotdir: true},
		{name: "fish custom directory", shell: "fish"},
		{name: "unsupported", shell: "sh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			t.Parallel()
			shell, _ := exec.LookPath(tc.shell)
			// Bash resolves symlinked working directories, including macOS /var.
			home, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(err)
			destination := filepath.Join(home, ".local", "bin")
			manual := `export PATH="$PATH":'` + destination + `'`
			installDir := destination
			if tc.relative {
				installDir = "bin with spaces"
				destination = filepath.Join(home, installDir)
			}
			path := tools
			switch tc.pathEntry {
			case "exact":
				require.NoError(os.MkdirAll(filepath.Dir(destination), 0o700))
				require.NoError(os.Mkdir(filepath.Join(home, "target"), 0o700))
				require.NoError(os.Symlink(filepath.Join(home, "target"), destination))
				path += ":" + destination
			case "sibling":
				path += ":" + destination + "ary"
			}
			profiles := map[string]string{".bashrc": "# preserved", ".profile": "# preserved"}
			switch tc.shell {
			case "zsh":
				profiles = map[string]string{".zshenv": "# preserved", "zsh/.zshenv": "# preserved"}
				if tc.exportZdotdir {
					profiles[".zshenv"] = `export ZDOTDIR="$HOME/zsh"`
				}
			case "fish":
				profiles = map[string]string{"config/fish/config.fish": "# preserved"}
			}
			if tc.loginProfile {
				profiles[".bash_profile"] = "# preserved\n. \"$HOME/.bashrc\""
			}
			for profile, content := range profiles {
				if tc.relative {
					profiles[profile] = ""
					continue
				}
				file := filepath.Join(home, profile)
				require.NoError(os.MkdirAll(filepath.Dir(file), 0o700))
				require.NoError(os.WriteFile(file, []byte(content), 0o600))
			}
			env := []string{"HOME=" + home, "SHELL=/bin/" + tc.shell, "PATH=" + path, "TMPDIR=" + home,
				"MSGVAULT_INSTALL_DIR=" + installDir, "MSGVAULT_NO_MODIFY_PATH=" + tc.optOut,
				"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
				"FIXTURE=" + fixture}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			for run := range 2 {
				cmd := exec.CommandContext(ctx, bash, script)
				cmd.Env = append(append([]string{}, env...), "PATH="+transport+":"+path)
				if tc.exportZdotdir {
					cmd.Env = append(cmd.Env, "ZDOTDIR="+filepath.Join(home, "zsh"))
				}
				cmd.Dir = home
				output, err := cmd.CombinedOutput()
				require.NoError(err, string(output))
				if tc.optOut != "" || tc.shell == "sh" {
					assert.NotContains(string(output), "Open a new terminal")
					if tc.shell == "sh" {
						assert.Contains(string(output), "Configure PATH manually for your shell.")
						assert.Contains(string(output), destination+"'/msgvault\n")
						assert.Contains(string(output), "\n  "+manual+"\n")
					} else {
						assert.Contains(string(output), "Run in your current shell:")
					}
				} else if tc.pathEntry != "exact" {
					assert.Contains(string(output), "Open a new terminal, or run:")
				}
				for profile, original := range profiles {
					data, err := os.ReadFile(filepath.Join(home, profile))
					require.NoError(err)
					if tc.optOut != "" || tc.pathEntry == "exact" || tc.shell == "sh" || (tc.loginProfile && profile == ".profile") {
						assert.Equal(original, string(data))
						continue
					}
					if run == 0 {
						assert.Contains(string(output), filepath.Join(home, profile))
					}
					assert.Regexp("^"+regexp.QuoteMeta(original)+"\n[^\n]+\n$", string(data))
					line := strings.TrimSuffix(strings.TrimPrefix(string(data), original+"\n"), "\n")
					assert.Contains(string(output), "\n  "+line+"\n")
				}
			}
			if tc.optOut != "" || tc.pathEntry == "exact" {
				return
			}
			probe := `command -v msgvault; msgvault; printf '\nTEST_PATH=%s\n' "$PATH"`
			if tc.shell == "sh" {
				probe = manual + "; " + probe
			}
			if tc.shell == "fish" {
				probe = `command -s msgvault; msgvault; printf '\nTEST_PATH=%s\n' (string join : $PATH)`
			}
			starts := [][]string{}
			if tc.shell == "zsh" && shell == "" {
				for profile := range profiles {
					starts = append(starts, []string{bash, "-c", `. "$1"; ` + probe, "source-profile", filepath.Join(home, profile)})
				}
			}
			if shell != "" {
				starts = append(starts, []string{shell, "-ic", probe})
				if tc.shell == "bash" {
					starts = append(starts, []string{shell, "--login", "-ic", probe})
				}
			}
			for _, args := range starts {
				cmd := exec.CommandContext(ctx, args[0], args[1:]...)
				cmd.Env, cmd.Dir = env, fixture
				output, err := cmd.CombinedOutput()
				require.NoError(err, string(output))
				assert.Contains(string(output), destination+"/msgvault\n")
				assert.Contains(string(output), "installed sentinel\n")
				_, value, found := strings.Cut(string(output), "\nTEST_PATH=")
				require.True(found, string(output))
				count := 0
				for entry := range strings.SplitSeq(strings.TrimSpace(value), ":") {
					if entry == destination {
						count++
					}
				}
				assert.Equal(1, count)
			}
			if shell == "" {
				t.Skipf("%s not installed; startup not checked", tc.shell)
			}
		})
	}
}

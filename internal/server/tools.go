package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var branchNameRegex = regexp.MustCompile(`^[a-zA-Z0-9._/-]+$`)

const phpMyAdminTempDir = "/var/lib/phpmyadmin/tmp"

const guiServiceUnit = `[Unit]
Description=AgilePanel Web GUI Daemon
After=network.target caddy.service mariadb.service

[Service]
Type=simple
User=root
WorkingDirectory=/usr/local/bin
ExecStart=/usr/local/bin/agilepanel-gui
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`

// setFirewallPort allows or blocks a TCP port in UFW or firewalld.
func setFirewallPort(port string, allow bool) {
	if _, err := exec.LookPath("ufw"); err == nil {
		if allow {
			fmt.Printf("Tools: Opening port %s in UFW...\n", port)
			_ = exec.Command("ufw", "allow", port+"/tcp").Run()
		} else {
			fmt.Printf("Tools: Removing port %s from UFW...\n", port)
			_ = exec.Command("ufw", "deny", port+"/tcp").Run()
			_ = exec.Command("ufw", "delete", "allow", port+"/tcp").Run()
		}
	} else if _, err := exec.LookPath("firewall-cmd"); err == nil {
		if allow {
			fmt.Printf("Tools: Opening port %s in firewalld...\n", port)
			_ = exec.Command("firewall-cmd", "--permanent", "--add-port="+port+"/tcp").Run()
		} else {
			fmt.Printf("Tools: Removing port %s from firewalld...\n", port)
			_ = exec.Command("firewall-cmd", "--permanent", "--remove-port="+port+"/tcp").Run()
		}
		_ = exec.Command("firewall-cmd", "--reload").Run()
	}
}

// writePhpMyAdminConfig writes a clean config.inc.php and provisions a private temp directory.
func writePhpMyAdminConfig(destDir string, headerNote string) error {
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return fmt.Errorf("failed to generate blowfish secret: %w", err)
	}
	blowfishSecret := hex.EncodeToString(secretBytes)

	configPath := filepath.Join(destDir, "config.inc.php")
	configContent := "<?php\n" +
		"/**\n" +
		" * AgilePanel - phpMyAdmin Configuration\n" +
		" * " + headerNote + "\n" +
		" */\n" +
		"declare(strict_types=1);\n\n" +
		"$cfg['blowfish_secret'] = '" + blowfishSecret + "';\n\n" +
		"$i = 0;\n" +
		"$i++;\n\n" +
		"/* Server configuration */\n" +
		"$cfg['Servers'][$i]['auth_type']       = 'cookie';\n" +
		"$cfg['Servers'][$i]['host']            = '127.0.0.1';\n" +
		"$cfg['Servers'][$i]['connect_type']    = 'tcp';\n" +
		"$cfg['Servers'][$i]['compress']        = false;\n" +
		"$cfg['Servers'][$i]['AllowNoPassword'] = false;\n\n" +
		"/* Upload/Save directories */\n" +
		"$cfg['UploadDir'] = '';\n" +
		"$cfg['SaveDir']   = '';\n\n" +
		"/* Private temp directory for phpMyAdmin */\n" +
		"$cfg['TempDir'] = '" + phpMyAdminTempDir + "/';\n"

	if err := os.WriteFile(configPath, []byte(configContent), 0640); err != nil {
		return fmt.Errorf("failed to write phpMyAdmin config: %w", err)
	}

	if err := os.MkdirAll(phpMyAdminTempDir, 0700); err != nil {
		return fmt.Errorf("failed to create phpMyAdmin temp dir: %w", err)
	}
	_ = exec.Command("chown", "-R", "www-data:www-data", phpMyAdminTempDir).Run()
	_ = exec.Command("chmod", "0700", phpMyAdminTempDir).Run()

	_ = exec.Command("chown", "-R", "www-data:www-data", destDir).Run()
	_ = exec.Command("chmod", "-R", "0755", destDir).Run()
	_ = exec.Command("chmod", "0640", configPath).Run()
	return nil
}

// resolveGuiDownloadURL returns the validated download URL for the GUI binary.
func resolveGuiDownloadURL() (string, error) {
	branch := os.Getenv("AGILEPANEL_UPDATE_BRANCH")
	if branch != "" {
		if !branchNameRegex.MatchString(branch) || strings.Contains(branch, "..") {
			return "", fmt.Errorf("invalid AGILEPANEL_UPDATE_BRANCH value %q", branch)
		}
		fmt.Printf("Tools: Using branch override '%s'...\n", branch)
		return fmt.Sprintf("https://raw.githubusercontent.com/webtechj/agilepanel-gui/%s/agilepanel-gui-linux-amd64", branch), nil
	}
	return "https://github.com/webtechj/agilepanel-gui/releases/latest/download/agilepanel-gui-linux-amd64", nil
}

// ensureGuiService writes the systemd unit file if missing (or when force is true).
func ensureGuiService(force bool) error {
	servicePath := "/etc/systemd/system/agilepanel-gui.service"
	if !force {
		if _, err := os.Stat(servicePath); err == nil {
			return nil
		}
	}
	if err := os.WriteFile(servicePath, []byte(guiServiceUnit), 0644); err != nil {
		return fmt.Errorf("failed to write systemd service file: %w", err)
	}
	_ = exec.Command("systemctl", "daemon-reload").Run()
	_ = exec.Command("systemctl", "enable", "agilepanel-gui").Run()
	return nil
}

// downloadGuiBinaryAtomically downloads the GUI binary to a temp file in the target dir before replacing destPath.
func downloadGuiBinaryAtomically(destPath string) error {
	guiURL, err := resolveGuiDownloadURL()
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), ".agilepanel-gui-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	tmpFile.Close()
	defer os.Remove(tmpPath)

	downloadCmd := exec.Command("curl", "-fsSL", "--proto", "=https", "--tlsv1.2", "-o", tmpPath, guiURL)
	if err := downloadCmd.Run(); err != nil {
		return fmt.Errorf("failed to download agilepanel-gui binary: %w", err)
	}

	info, err := os.Stat(tmpPath)
	if err != nil || info.Size() < 1024*1024 {
		return fmt.Errorf("downloaded agilepanel-gui binary is truncated or invalid")
	}
	if err := os.Chmod(tmpPath, 0755); err != nil {
		return fmt.Errorf("failed to set execution permission on GUI binary: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("failed to install GUI binary: %w", err)
	}
	return nil
}

// InstallPhpMyAdmin downloads and configures phpMyAdmin in /usr/share/phpmyadmin.
func InstallPhpMyAdmin() error {
	destDir := "/usr/share/phpmyadmin"

	if runtime.GOOS != "linux" {
		// Mock installation for testing on Windows
		fmt.Printf("Tools (Mock): Installing phpMyAdmin to %s...\n", destDir)
		mockDir := filepath.Join("usr", "share", "phpmyadmin")
		_ = os.MkdirAll(mockDir, 0755)
		_ = os.WriteFile(filepath.Join(mockDir, "index.php"), []byte("<?php echo 'phpMyAdmin Mock'; ?>"), 0644)
		_ = os.WriteFile(filepath.Join(mockDir, "config.inc.php"), []byte("<?php $cfg['blowfish_secret'] = 'mock'; ?>"), 0644)
		fmt.Println("Tools (Mock): Configured config.inc.php with secure blowfish secret.")
		return nil
	}

	// Check if already installed
	if _, err := os.Stat(destDir); err == nil {
		return fmt.Errorf("phpMyAdmin is already installed at %s", destDir)
	}

	fmt.Println("Tools: Downloading phpMyAdmin 5.2.1...")
	tmpZipFile, err := os.CreateTemp("", "agilepanel-pma-*.zip")
	if err != nil {
		return fmt.Errorf("failed to create temp zip file: %w", err)
	}
	tmpZip := tmpZipFile.Name()
	tmpZipFile.Close()
	defer os.Remove(tmpZip)

	downloadCmd := exec.Command("curl", "-fsSL", "--proto", "=https", "--tlsv1.2", "-o", tmpZip, "https://files.phpmyadmin.net/phpMyAdmin/5.2.1/phpMyAdmin-5.2.1-all-languages.zip")
	if err := downloadCmd.Run(); err != nil {
		return fmt.Errorf("failed to download phpMyAdmin zip: %w", err)
	}

	fmt.Println("Tools: Extracting phpMyAdmin...")
	tmpExtractDir, err := os.MkdirTemp("", "agilepanel-pma-extract-*")
	if err != nil {
		return fmt.Errorf("failed to create temp extract dir: %w", err)
	}
	defer os.RemoveAll(tmpExtractDir)

	if err := SafeExtractZip(tmpZip, tmpExtractDir); err != nil {
		return fmt.Errorf("failed to safely extract phpMyAdmin: %w", err)
	}

	// The extracted folder is usually phpMyAdmin-5.2.1-all-languages
	extractedFolders, err := os.ReadDir(tmpExtractDir)
	if err != nil || len(extractedFolders) == 0 {
		return fmt.Errorf("failed to locate extracted folder: %v", err)
	}
	srcDir := filepath.Join(tmpExtractDir, extractedFolders[0].Name())

	// Ensure parent destination directory exists
	if err := os.MkdirAll(filepath.Dir(destDir), 0755); err != nil {
		return fmt.Errorf("failed to create destination parent folder: %w", err)
	}

	// Move to /usr/share/phpmyadmin
	moveCmd := exec.Command("mv", srcDir, destDir)
	if err := moveCmd.Run(); err != nil {
		return fmt.Errorf("failed to move phpMyAdmin to destination: %w", err)
	}

	// Write a complete config.inc.php from scratch with a private temp directory
	fmt.Println("Tools: Generating phpMyAdmin secure config...")
	if err := writePhpMyAdminConfig(destDir, "Generated automatically. Do not edit manually."); err != nil {
		return err
	}

	// Configure firewall rules for port 8888
	setFirewallPort("8888", true)

	fmt.Println("Tools: phpMyAdmin successfully installed and secured.")
	return nil
}

// FixPhpMyAdminConfig regenerates config.inc.php for an existing phpMyAdmin installation.
// Use this to recover from config errors without reinstalling.
func FixPhpMyAdminConfig() error {
	destDir := "/usr/share/phpmyadmin"

	if runtime.GOOS != "linux" {
		fmt.Println("Tools (Mock): Regenerating phpMyAdmin config.inc.php")
		return nil
	}

	if _, err := os.Stat(destDir); os.IsNotExist(err) {
		return fmt.Errorf("phpMyAdmin is not installed at %s. Run 'ap tool install phpmyadmin' first", destDir)
	}

	if err := writePhpMyAdminConfig(destDir, "Regenerated automatically by 'ap tool fix-phpmyadmin'."); err != nil {
		return err
	}

	fmt.Println("Tools: phpMyAdmin config.inc.php regenerated successfully.")
	return nil
}

// InstallGui downloads the pre-compiled AgilePanel Web GUI, configures systemd, starts the service, and configures firewall rules.
func InstallGui() error {
	destPath := "/usr/local/bin/agilepanel-gui"

	if runtime.GOOS != "linux" {
		fmt.Printf("Tools (Mock): Installing AgilePanel Web GUI addon to %s...\n", destPath)
		return nil
	}

	// Ensure system dependencies for backup/restore (zip/unzip) are present
	fmt.Println("Tools: Ensuring system zip and unzip utility packages are installed...")
	_ = exec.Command("apt-get", "install", "-y", "zip", "unzip").Run()

	// Stop service if running before atomic binary replacement
	fmt.Println("Tools: Stopping existing agilepanel-gui daemon...")
	_ = exec.Command("systemctl", "stop", "agilepanel-gui").Run()

	fmt.Println("Tools: Downloading AgilePanel GUI companion binary...")
	if err := downloadGuiBinaryAtomically(destPath); err != nil {
		return err
	}

	fmt.Println("Tools: Configuring systemd service 'agilepanel-gui.service'...")
	if err := ensureGuiService(true); err != nil {
		return err
	}

	fmt.Println("Tools: Enabling and starting agilepanel-gui service...")
	if err := exec.Command("systemctl", "restart", "agilepanel-gui").Run(); err != nil {
		return fmt.Errorf("failed to start agilepanel-gui service: %w", err)
	}

	// Configure firewall rules for port 8889
	setFirewallPort("8889", true)

	fmt.Println("Tools: AgilePanel Web GUI successfully installed and started.")
	return nil
}

// DisableGui stops and disables the agilepanel-gui systemd service and blocks port 8889.
func DisableGui() error {
	if runtime.GOOS != "linux" {
		fmt.Println("Tools (Mock): Disabling AgilePanel Web GUI addon...")
		return nil
	}

	fmt.Println("Tools: Stopping agilepanel-gui daemon...")
	_ = exec.Command("systemctl", "stop", "agilepanel-gui").Run()

	fmt.Println("Tools: Disabling agilepanel-gui service...")
	_ = exec.Command("systemctl", "disable", "agilepanel-gui").Run()

	// Block/remove firewall rules for port 8889
	setFirewallPort("8889", false)

	fmt.Println("Tools: AgilePanel Web GUI successfully disabled.")
	return nil
}

// EnableGui starts and enables the agilepanel-gui systemd service and opens port 8889.
func EnableGui() error {
	destPath := "/usr/local/bin/agilepanel-gui"

	if runtime.GOOS != "linux" {
		fmt.Println("Tools (Mock): Enabling AgilePanel Web GUI addon...")
		return nil
	}

	// Check if already installed / binary exists
	if _, err := os.Stat(destPath); os.IsNotExist(err) {
		return fmt.Errorf("AgilePanel Web GUI is not installed. Run 'ap install gui' first")
	}

	// Ensure systemd service is configured
	if err := ensureGuiService(false); err != nil {
		return err
	}

	fmt.Println("Tools: Enabling agilepanel-gui service...")
	_ = exec.Command("systemctl", "enable", "agilepanel-gui").Run()

	fmt.Println("Tools: Starting agilepanel-gui service...")
	if err := exec.Command("systemctl", "restart", "agilepanel-gui").Run(); err != nil {
		return fmt.Errorf("failed to start agilepanel-gui service: %w", err)
	}

	// Configure firewall rules for port 8889
	setFirewallPort("8889", true)

	fmt.Println("Tools: AgilePanel Web GUI successfully enabled.")
	return nil
}

// UpdateGui downloads the latest AgilePanel Web GUI binary from GitHub, replaces the existing one, and restarts the service.
func UpdateGui() error {
	destPath := "/usr/local/bin/agilepanel-gui"

	if runtime.GOOS != "linux" {
		fmt.Printf("Tools (Mock): Updating AgilePanel Web GUI to latest version...\n")
		return nil
	}

	// Check if already installed / binary exists
	if _, err := os.Stat(destPath); os.IsNotExist(err) {
		return fmt.Errorf("AgilePanel Web GUI is not installed. Run 'ap install gui' first")
	}

	// Stop service if running before atomic binary replacement
	fmt.Println("Tools: Stopping existing agilepanel-gui daemon...")
	_ = exec.Command("systemctl", "stop", "agilepanel-gui").Run()

	fmt.Println("Tools: Downloading latest AgilePanel GUI companion binary from GitHub...")
	if err := downloadGuiBinaryAtomically(destPath); err != nil {
		return err
	}

	// Re-create service file if it doesn't exist (safety fallback)
	if err := ensureGuiService(false); err != nil {
		return err
	}

	fmt.Println("Tools: Starting updated agilepanel-gui service...")
	if err := exec.Command("systemctl", "restart", "agilepanel-gui").Run(); err != nil {
		return fmt.Errorf("failed to restart agilepanel-gui service: %w", err)
	}

	fmt.Println("Tools: AgilePanel Web GUI successfully updated.")
	return nil
}

// GetGuiInfo returns whether the GUI addon is installed and its version.
func GetGuiInfo() (bool, string) {
	guiPath := "/usr/local/bin/agilepanel-gui"
	if runtime.GOOS == "windows" {
		// Try to find the executable in the parent directory for development/mocking
		devPath := filepath.Join("..", "agilepanel-gui", "agilepanel-gui.exe")
		if _, err := os.Stat(devPath); err == nil {
			guiPath = devPath
		} else {
			guiPath = "./agilepanel-gui.exe"
		}
	}

	if _, err := os.Stat(guiPath); err != nil {
		return false, ""
	}

	// Try executing with --version flag
	cmd := exec.Command(guiPath, "--version")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err == nil {
		version := strings.TrimSpace(out.String())
		version = strings.TrimPrefix(version, "agilepanel-gui version ")
		version = strings.TrimPrefix(version, "version ")
		if version != "" {
			return true, version
		}
	}

	return true, "1.1.0"
}




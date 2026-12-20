package server

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"text/template"

	"agilepanel/internal/config"
)

const phpPoolTemplateStr = `[{{.Domain}}]
user = {{.SystemUser}}
group = {{.SystemUser}}

listen = /run/php/php{{.PHPVersion}}-fpm-{{.Domain}}.sock
listen.owner = caddy
listen.group = caddy
listen.mode = 0660

{{if eq .PM "dynamic"}}
pm = dynamic
pm.max_children = {{.MaxChildren}}
pm.start_servers = {{.StartServers}}
pm.min_spare_servers = {{.MinSpareServers}}
pm.max_spare_servers = {{.MaxSpareServers}}
pm.max_requests = 500
{{else}}
pm = ondemand
pm.max_children = {{.MaxChildren}}
pm.process_idle_timeout = 10s
pm.max_requests = 300
{{end}}

pm.status_path = /fpm-status

php_admin_value[opcache.memory_consumption] = {{.OpcacheMemory}}
php_admin_value[opcache.interned_strings_buffer] = {{.OpcacheStrings}}
php_admin_value[opcache.max_accelerated_files] = 20000
php_admin_value[opcache.validate_timestamps] = 1
php_admin_value[opcache.revalidate_freq] = 2
php_admin_value[memory_limit] = {{.MemoryLimit}}
php_admin_value[upload_max_filesize] = 100M
php_admin_value[post_max_size] = 100M
php_admin_value[max_execution_time] = {{.MaxExecutionTime}}
php_admin_value[max_input_vars] = {{.MaxInputVars}}
php_admin_value[disable_functions] = exec,shell_exec,system,passthru,popen,proc_open,show_source,pcntl_exec,dl,posix_kill,posix_mkfifo,posix_setpgid,posix_setsid,posix_setuid
php_admin_value[upload_tmp_dir] = /var/www/{{.Domain}}/tmp/
php_admin_value[sys_temp_dir] = /var/www/{{.Domain}}/tmp/
php_admin_value[session.save_path] = /var/www/{{.Domain}}/tmp/
php_admin_value[open_basedir] = /var/www/{{.Domain}}/:/usr/share/php/
`

// CalculatePHPMaxChildren dynamically bounds max_children according to available RAM and workload.
func CalculatePHPMaxChildren(totalRAMKB int64, siteType string) int {
	if totalRAMKB <= 0 {
		if siteType == "woocommerce" {
			return 16
		}
		return 10
	}
	totalRAMMB := totalRAMKB / 1024

	// 1. Operating system and core daemons reserve
	var osReserveMB int64 = 512
	if totalRAMMB <= 1024 {
		osReserveMB = 384
	} else if totalRAMMB <= 2048 {
		osReserveMB = 512
	} else if totalRAMMB <= 4096 {
		osReserveMB = 768
	} else if totalRAMMB <= 8192 {
		osReserveMB = 1024
	} else {
		osReserveMB = 1536
	}

	// 2. Subtract MariaDB buffer pool
	dbBufferMB := int64(CalculateBufferPoolMB(totalRAMMB))

	// 3. Subtract Redis cache memory
	var redisMB int64 = 64
	if totalRAMMB <= 1024 {
		redisMB = 64
	} else if totalRAMMB <= 4096 {
		redisMB = 128
	} else if totalRAMMB <= 8192 {
		redisMB = 256
	} else {
		redisMB = 512
	}

	// Net RAM available for PHP workers
	netPHPRAM := totalRAMMB - osReserveMB - dbBufferMB - redisMB
	if netPHPRAM < 256 {
		netPHPRAM = 256 // Guarantee minimal operational headroom
	}

	// 4. Memory footprint by workload type
	workerMB := 55 // Standard WordPress / PHP process footprint
	if siteType == "woocommerce" {
		workerMB = 85 // WooCommerce requires higher memory per worker
	}

	maxChildren := int(netPHPRAM / int64(workerMB))
	if maxChildren < 4 {
		maxChildren = 4
	}
	// Bound upper ceiling per individual pool to prevent single-site resource starvation
	if maxChildren > 120 {
		maxChildren = 120
	}
	return maxChildren
}

// CalculateMultiSitePHPMaxChildren dynamically bounds max_children according to available RAM, site count, and workload.
// It leverages aggressive Cloudflare CDN edge caching and Redis object cache to lower raw PHP concurrency requirements,
// ensuring strict immunity against Out-Of-Memory (OOM) killer crashes on 1GB - 4GB VPS servers.
func CalculateMultiSitePHPMaxChildren(totalRAMKB int64, siteType string, totalSites int) int {
	if totalSites <= 1 {
		return CalculatePHPMaxChildren(totalRAMKB, siteType)
	}

	singleMax := CalculatePHPMaxChildren(totalRAMKB, siteType)
	totalRAMMB := totalRAMKB / 1024
	if totalRAMKB <= 0 {
		totalRAMMB = 2048 // Fallback nominal baseline
	}

	var balanced int
	if totalRAMMB <= 2048 {
		// Strict non-overcommit on low-memory servers (<= 2GB) to protect MariaDB/system daemons:
		// Total PHP capacity is evenly partitioned across hosted pools.
		balanced = singleMax / totalSites
	} else if totalRAMMB <= 4096 {
		// 4GB VPS allows a 1.25x burst multiplier because Redis object cache & Cloudflare absorb traffic
		balanced = int(float64(singleMax) * (1.25 / float64(totalSites)))
	} else {
		// 8GB+ VPS allows flexible burst overcommit (2.0x factor)
		balanced = int(float64(singleMax) * (2.0 / float64(totalSites)))
	}

	// Floor of 1 for standard sites on multi-site servers prevents collective OOM exhaustion.
	// WooCommerce requires at least 2 workers if RAM >= 2GB, or 1 worker if strictly 1GB.
	minFloor := 1
	if siteType == "woocommerce" && totalRAMMB >= 2048 {
		minFloor = 2
	}

	if balanced < minFloor {
		balanced = minFloor
	}
	if balanced > singleMax {
		balanced = singleMax
	}
	return balanced
}

// CalculateOpcacheSettings dynamically scales OPcache memory according to physical RAM.
func CalculateOpcacheSettings(totalRAMKB int64) (memoryMB int, stringsMB int) {
	if totalRAMKB <= 0 {
		return 256, 16
	}
	totalRAMMB := totalRAMKB / 1024
	if totalRAMMB <= 1024 {
		return 64, 8
	} else if totalRAMMB <= 2048 {
		return 128, 16
	} else if totalRAMMB <= 8192 {
		return 256, 32
	}
	return 512, 64
}

// GeneratePHPPool generates the PHP-FPM pool configuration string.
func GeneratePHPPool(site *config.SiteConfig) (string, error) {
	return GeneratePHPPoolWithSiteCount(site, 0)
}

// GeneratePHPPoolWithSiteCount generates the PHP-FPM pool configuration string factoring in total hosted sites.
func GeneratePHPPoolWithSiteCount(site *config.SiteConfig, totalSites int) (string, error) {
	if totalSites <= 0 {
		statePath := config.GetStatePath()
		if s, err := config.ReadState(statePath); err == nil && len(s.Sites) > 0 {
			totalSites = len(s.Sites)
		} else {
			totalSites = 1
		}
	}

	totalRAM, _, _ := readLinuxMemory()
	maxChildren := CalculateMultiSitePHPMaxChildren(totalRAM, site.Type, totalSites)
	opcacheMem, opcacheStrings := CalculateOpcacheSettings(totalRAM)

	totalRAMMB := totalRAM / 1024

	// Smart Adaptive PM policy:
	// - ondemand is enforced on low-spec VPS (<= 1GB) and when pool capacity is tight (maxChildren < 4) to release
	//   100% of RAM when idle. Together with Redis and Cloudflare, idle pools consume 0MB RSS.
	// - dynamic is enabled on >= 2GB servers (totalRAMMB >= 1900) for WooCommerce with sufficient headroom (maxChildren >= 4) to keep
	//   checkout and cart workers warm.
	pmMode := "ondemand"
	if site.Type == "woocommerce" && totalRAMMB >= 1900 && maxChildren >= 4 {
		pmMode = "dynamic"
	}

	// Dynamic PM server allocations with PHP-FPM invariant bounds:
	// min_spare <= start_servers <= max_spare <= max_children
	minSpare := maxChildren / 8
	if minSpare < 1 {
		minSpare = 1
	}
	maxSpare := maxChildren / 3
	if maxSpare < 2 {
		maxSpare = 2
	}
	if maxSpare > maxChildren {
		maxSpare = maxChildren
	}
	if minSpare > maxSpare {
		minSpare = maxSpare
	}
	startServers := (minSpare + maxSpare) / 2
	if startServers < minSpare {
		startServers = minSpare
	}
	if startServers > maxSpare {
		startServers = maxSpare
	}

	memoryLimit := site.MemoryLimit
	if memoryLimit == "" {
		if site.Type == "woocommerce" {
			memoryLimit = "256M"
		} else {
			memoryLimit = "128M"
		}
	}

	maxExecutionTime := site.MaxExecutionTime
	if maxExecutionTime <= 0 {
		if memoryLimit == "256M" || memoryLimit == "512M" || site.Type == "woocommerce" {
			maxExecutionTime = 300
		} else {
			maxExecutionTime = 60
		}
	}

	maxInputVars := site.MaxInputVars
	if maxInputVars <= 0 {
		if memoryLimit == "256M" || memoryLimit == "512M" || site.Type == "woocommerce" {
			maxInputVars = 5000
		} else {
			maxInputVars = 1000
		}
	}

	if strings.ContainsAny(site.Domain, "\r\n\x00[]") ||
		strings.ContainsAny(site.SystemUser, "\r\n\x00[]") ||
		strings.ContainsAny(site.PHPVersion, "\r\n\x00[]") ||
		strings.ContainsAny(memoryLimit, "\r\n\x00[]") {
		return "", fmt.Errorf("invalid characters in PHP pool configuration for %q", site.Domain)
	}

	tmpl, err := template.New("phppool").Parse(phpPoolTemplateStr)
	if err != nil {
		return "", fmt.Errorf("failed to parse PHP pool template: %w", err)
	}

	data := struct {
		Domain           string
		SystemUser       string
		PHPVersion       string
		PM               string
		MaxChildren      int
		StartServers     int
		MinSpareServers  int
		MaxSpareServers  int
		OpcacheMemory    int
		OpcacheStrings   int
		MemoryLimit      string
		MaxExecutionTime int
		MaxInputVars     int
	}{
		Domain:           site.Domain,
		SystemUser:       site.SystemUser,
		PHPVersion:       site.PHPVersion,
		PM:               pmMode,
		MaxChildren:      maxChildren,
		StartServers:     startServers,
		MinSpareServers:  minSpare,
		MaxSpareServers:  maxSpare,
		OpcacheMemory:    opcacheMem,
		OpcacheStrings:   opcacheStrings,
		MemoryLimit:      memoryLimit,
		MaxExecutionTime: maxExecutionTime,
		MaxInputVars:     maxInputVars,
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute PHP pool template: %w", err)
	}

	return buf.String(), nil
}

// GetPHPPoolPath returns the target filepath of the pool configuration.
func GetPHPPoolPath(version string, domain string) string {
	if runtime.GOOS != "linux" {
		// Mock folder in current workspace for local debug/verification on Windows
		return filepath.Join("etc", "php", version, "fpm", "pool.d", domain+".conf")
	}
	return fmt.Sprintf("/etc/php/%s/fpm/pool.d/%s.conf", version, domain)
}

// WritePHPPool writes the generated PHP pool configuration to disk.
func WritePHPPool(site *config.SiteConfig) error {
	return WritePHPPoolWithSiteCount(site, 0)
}

// WritePHPPoolWithSiteCount writes the generated PHP pool configuration factoring in total hosted sites.
func WritePHPPoolWithSiteCount(site *config.SiteConfig, totalSites int) error {
	content, err := GeneratePHPPoolWithSiteCount(site, totalSites)
	if err != nil {
		return err
	}

	poolPath := GetPHPPoolPath(site.PHPVersion, site.Domain)
	
	dir := filepath.Dir(poolPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create PHP pool folder: %w", err)
	}

	if err := os.WriteFile(poolPath, []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write PHP pool to %s: %w", poolPath, err)
	}

	fmt.Printf("PHP: Generated pool config written to %s successfully.\n", poolPath)
	return nil
}

// DeletePHPPool deletes the PHP pool configuration.
func DeletePHPPool(version string, domain string) error {
	poolPath := GetPHPPoolPath(version, domain)
	if _, err := os.Stat(poolPath); err == nil {
		if err := os.Remove(poolPath); err != nil {
			return fmt.Errorf("failed to delete PHP pool file %s: %w", poolPath, err)
		}
		fmt.Printf("PHP: Removed pool config at %s.\n", poolPath)
	}
	return nil
}

// ReloadPHP triggers a systemctl reload for the given PHP version.
func ReloadPHP(version string) error {
	serviceName := fmt.Sprintf("php%s-fpm", version)
	
	if runtime.GOOS != "linux" {
		fmt.Printf("PHP (Mock): systemctl reload %s\n", serviceName)
		return nil
	}

	cmd := exec.Command("systemctl", "reload", serviceName)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to reload PHP-FPM service: %v (stderr: %s)", err, stderr.String())
	}

	fmt.Printf("PHP: Reloaded %s successfully.\n", serviceName)
	return nil
}

// PHPPoolConfig encapsulates parsed PHP-FPM pool parameters from disk.
type PHPPoolConfig struct {
	Domain                    string
	PHPVersion                string
	FilePath                  string
	PM                        string
	MaxChildren               int
	StartServers              int
	MinSpareServers           int
	MaxSpareServers           int
	MemoryLimit               string
	OpcacheValidateTimestamps int
	OpcacheRevalidateFreq     int
	DisableFunctions          string
	OpenBasedir               string
}

var (
	rePoolPM             = regexp.MustCompile(`^\s*pm\s*=\s*([a-zA-Z0-9_-]+)`)
	rePoolMaxChildren    = regexp.MustCompile(`^\s*pm\.max_children\s*=\s*(\d+)`)
	rePoolStartServers   = regexp.MustCompile(`^\s*pm\.start_servers\s*=\s*(\d+)`)
	rePoolMinSpare       = regexp.MustCompile(`^\s*pm\.min_spare_servers\s*=\s*(\d+)`)
	rePoolMaxSpare       = regexp.MustCompile(`^\s*pm\.max_spare_servers\s*=\s*(\d+)`)
	rePoolMem            = regexp.MustCompile(`^\s*php_(?:admin_)?value\[memory_limit\]\s*=\s*([^ \r\n;]+)`)
	rePoolOpcacheVal     = regexp.MustCompile(`^\s*php_(?:admin_)?value\[opcache\.validate_timestamps\]\s*=\s*(\d+)`)
	rePoolOpcacheFreq    = regexp.MustCompile(`^\s*php_(?:admin_)?value\[opcache\.revalidate_freq\]\s*=\s*(\d+)`)
	rePoolDisableFuncs   = regexp.MustCompile(`^\s*php_(?:admin_)?value\[disable_functions\]\s*=\s*([^ \r\n;]+)`)
	rePoolOpenBasedir    = regexp.MustCompile(`^\s*php_(?:admin_)?value\[open_basedir\]\s*=\s*([^ \r\n;]+)`)
)

// ReadPHPPoolConfig parses an existing PHP-FPM pool configuration file from disk.
func ReadPHPPoolConfig(version string, domain string) (*PHPPoolConfig, error) {
	poolPath := GetPHPPoolPath(version, domain)
	f, err := os.Open(poolPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cfg := &PHPPoolConfig{
		Domain:                    domain,
		PHPVersion:                version,
		FilePath:                  poolPath,
		OpcacheValidateTimestamps: 1, // Default baseline if not overridden
	}

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "#") {
			continue
		}

		if m := rePoolPM.FindStringSubmatch(line); len(m) > 1 {
			cfg.PM = m[1]
		} else if m := rePoolMaxChildren.FindStringSubmatch(line); len(m) > 1 {
			cfg.MaxChildren, _ = strconv.Atoi(m[1])
		} else if m := rePoolStartServers.FindStringSubmatch(line); len(m) > 1 {
			cfg.StartServers, _ = strconv.Atoi(m[1])
		} else if m := rePoolMinSpare.FindStringSubmatch(line); len(m) > 1 {
			cfg.MinSpareServers, _ = strconv.Atoi(m[1])
		} else if m := rePoolMaxSpare.FindStringSubmatch(line); len(m) > 1 {
			cfg.MaxSpareServers, _ = strconv.Atoi(m[1])
		} else if m := rePoolMem.FindStringSubmatch(line); len(m) > 1 {
			cfg.MemoryLimit = m[1]
		} else if m := rePoolOpcacheVal.FindStringSubmatch(line); len(m) > 1 {
			cfg.OpcacheValidateTimestamps, _ = strconv.Atoi(m[1])
		} else if m := rePoolOpcacheFreq.FindStringSubmatch(line); len(m) > 1 {
			cfg.OpcacheRevalidateFreq, _ = strconv.Atoi(m[1])
		} else if m := rePoolDisableFuncs.FindStringSubmatch(line); len(m) > 1 {
			cfg.DisableFunctions = m[1]
		} else if m := rePoolOpenBasedir.FindStringSubmatch(line); len(m) > 1 {
			cfg.OpenBasedir = m[1]
		}
	}

	return cfg, scanner.Err()
}

// FindOrphanedPHPPools returns a list of PHP versions having an inactive pool file for this domain.
func FindOrphanedPHPPools(domain string, activeVersion string, supportedVersions []string) []string {
	var candidates []string
	seen := make(map[string]bool)
	for _, v := range supportedVersions {
		if !seen[v] {
			candidates = append(candidates, v)
			seen[v] = true
		}
	}
	for _, v := range []string{"7.4", "8.0", "8.1", "8.2", "8.3", "8.4"} {
		if !seen[v] {
			candidates = append(candidates, v)
			seen[v] = true
		}
	}

	var orphaned []string
	for _, v := range candidates {
		if v == activeVersion {
			continue
		}
		path := GetPHPPoolPath(v, domain)
		if _, err := os.Stat(path); err == nil {
			orphaned = append(orphaned, v)
		}
	}
	return orphaned
}

// DeleteOrphanedPHPPools removes all leftover pool configs for other PHP versions and reloads them.
func DeleteOrphanedPHPPools(domain string, activeVersion string, supportedVersions []string) ([]string, error) {
	orphaned := FindOrphanedPHPPools(domain, activeVersion, supportedVersions)
	var removed []string
	for _, v := range orphaned {
		if err := DeletePHPPool(v, domain); err == nil {
			removed = append(removed, v)
			_ = ReloadPHP(v)
		}
	}
	return removed, nil
}


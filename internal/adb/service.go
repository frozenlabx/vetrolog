package adb

import (
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"vetrolog/internal/db/types"

	_ "modernc.org/sqlite"
)

var limitRegex = regexp.MustCompile(`(?i)\bLIMIT\s+\d+`)

type remoteFileStat struct {
	size  int64
	mtime string
}

type dbCacheEntry struct {
	mu          sync.RWMutex
	localPath   string
	mainStat    remoteFileStat
	walStat     remoteFileStat
	shmStat     remoteFileStat
	journalStat remoteFileStat
	lastChecked time.Time
	tableCounts map[string]int64
	countsTime  time.Time
}

// Service provides high-level device, app, database inspection and SQL execution.
type Service struct {
	client     *Client
	cacheDir   string
	dbCaches   map[string]*dbCacheEntry
	dbCachesMu sync.RWMutex
	sqlPool    map[string]*sql.DB
	sqlPoolMu  sync.RWMutex
}

var defaultService *Service

// GetService returns the singleton ADB service.
func GetService() *Service {
	if defaultService == nil {
		home, _ := os.UserHomeDir()
		cacheDir := filepath.Join(home, ".vetrolog", "cache")
		_ = os.MkdirAll(cacheDir, 0755)
		defaultService = &Service{
			client:   GetClient(),
			cacheDir: cacheDir,
			dbCaches: make(map[string]*dbCacheEntry),
			sqlPool:  make(map[string]*sql.DB),
		}
	}
	return defaultService
}

func (s *Service) getOrCreateCacheEntry(cacheKey, localPath string) *dbCacheEntry {
	s.dbCachesMu.Lock()
	defer s.dbCachesMu.Unlock()

	entry, exists := s.dbCaches[cacheKey]
	if !exists {
		entry = &dbCacheEntry{
			localPath:   localPath,
			tableCounts: make(map[string]int64),
		}
		s.dbCaches[cacheKey] = entry
	}
	return entry
}

func (s *Service) closePoolDB(localPath string) {
	s.sqlPoolMu.Lock()
	defer s.sqlPoolMu.Unlock()
	if db, exists := s.sqlPool[localPath]; exists {
		_ = db.Close()
		delete(s.sqlPool, localPath)
	}
}

func (s *Service) getOrOpenDB(localPath string) (*sql.DB, error) {
	s.sqlPoolMu.RLock()
	db, exists := s.sqlPool[localPath]
	s.sqlPoolMu.RUnlock()
	if exists {
		return db, nil
	}

	s.sqlPoolMu.Lock()
	defer s.sqlPoolMu.Unlock()
	if db, exists := s.sqlPool[localPath]; exists {
		return db, nil
	}

	newDB, err := sql.Open("sqlite", localPath)
	if err != nil {
		return nil, err
	}

	newDB.SetMaxOpenConns(4)
	newDB.SetMaxIdleConns(4)
	newDB.SetConnMaxIdleTime(5 * time.Minute)

	// No journal_mode change here: the mode is stored in the database header, so
	// switching the local copy to WAL would convert the app's database when it is
	// pushed back. The copy keeps whatever mode the app uses.
	pragmas := []string{
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA cache_size = -64000;",   // 64MB memory page cache
		"PRAGMA temp_store = MEMORY;",
		"PRAGMA mmap_size = 268435456;", // 256MB memory mapped I/O
		"PRAGMA busy_timeout = 5000;",
	}
	for _, p := range pragmas {
		_, _ = newDB.Exec(p)
	}

	s.sqlPool[localPath] = newDB
	return newDB, nil
}

func parseRemoteLsOutput(out string) map[string]remoteFileStat {
	result := make(map[string]remoteFileStat)
	lines := strings.Split(out, "\n")
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "total") {
			continue
		}
		fields := strings.Fields(l)
		if len(fields) >= 8 {
			size, err := strconv.ParseInt(fields[4], 10, 64)
			if err != nil {
				continue
			}
			mtime := fields[5] + " " + fields[6]
			name := strings.Join(fields[7:], " ")
			result[name] = remoteFileStat{size: size, mtime: mtime}
			result[filepath.Base(name)] = remoteFileStat{size: size, mtime: mtime}
		}
	}
	return result
}

func (s *Service) ensureDatabaseSynced(deviceID, packageName, remotePath string, forceFresh bool) (*dbCacheEntry, error) {
	// Every database operation starts here: reject bad input before any adb call
	// or cache entry is created for it.
	if err := validateTarget(packageName, remotePath); err != nil {
		return nil, err
	}

	cacheKey := fmt.Sprintf("%s:%s:%s", deviceID, packageName, remotePath)
	fileName := filepath.Base(remotePath)
	localPath := s.getLocalCachePath(deviceID, packageName, fileName)

	entry := s.getOrCreateCacheEntry(cacheKey, localPath)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	// 1. Debounce check: if checked within last 1500ms and local file is intact, return immediately
	if !forceFresh && time.Since(entry.lastChecked) < 1500*time.Millisecond {
		if fi, err := os.Stat(localPath); err == nil && fi.Size() > 0 {
			return entry, nil
		}
	}

	// 2. Fast remote stat check (~20-30ms)
	// The path is quoted inside the script (the trailing * globs the -wal/-shm/
	// -journal siblings); RunAsScript quotes the script itself for the device shell.
	out, err := s.client.RunAsScript(deviceID, packageName, "ls -l "+QuotePosixShell(remotePath)+"* 2>/dev/null")
	if err != nil && strings.TrimSpace(out) == "" {
		// Fallback to local file if available
		if fi, errStat := os.Stat(localPath); errStat == nil && fi.Size() > 0 {
			return entry, nil
		}
		return nil, fmt.Errorf("failed inspecting remote database: %v", err)
	}

	stats := parseRemoteLsOutput(out)

	// Identify main stat
	mainStat, mainFound := stats[remotePath]
	if !mainFound {
		mainStat, mainFound = stats[fileName]
	}

	walStat, walFound := stats[remotePath+"-wal"]
	if !walFound {
		walStat, walFound = stats[fileName+"-wal"]
	}

	journalStat, journalFound := stats[remotePath+"-journal"]
	if !journalFound {
		journalStat, journalFound = stats[fileName+"-journal"]
	}

	localFi, localErr := os.Stat(localPath)
	localExists := localErr == nil && localFi.Size() > 0

	// If local file already exists on disk with matching remote size and entry is unhydrated,
	// hydrate entry from disk to avoid a redundant multi-hundred MB download on cold start.
	if localExists && mainFound && localFi.Size() == mainStat.size && entry.mainStat.size == 0 {
		entry.mainStat = mainStat
	}

	needFullPull := !localExists || (mainFound && (mainStat.size != entry.mainStat.size || mainStat.mtime != entry.mainStat.mtime))

	hasWal := walFound && walStat.size > 0
	hasJournal := journalFound && journalStat.size > 0
	needWal := hasWal && (needFullPull || walStat.size != entry.walStat.size || walStat.mtime != entry.walStat.mtime)
	needJournal := hasJournal && (needFullPull || journalStat.size != entry.journalStat.size || journalStat.mtime != entry.journalStat.mtime)
	dropWal := !hasWal && entry.walStat.size > 0
	dropJournal := !hasJournal && entry.journalStat.size > 0

	if needFullPull || needWal || needJournal || dropWal || dropJournal {
		// Open connections keep the previous -wal/-journal open (pulls replace
		// files by rename), so they would keep reading or even writing stale
		// state. Close them, and drop -shm: it is a cache SQLite rebuilds from
		// -wal, and one copied from the device would not match this host.
		s.closePoolDB(localPath)
		_ = os.Remove(localPath + "-shm")

		if needFullPull {
			if err := s.client.ExecOutCat(deviceID, packageName, remotePath, localPath); err != nil {
				return nil, err
			}
			entry.mainStat = mainStat
			entry.tableCounts = make(map[string]int64) // Invalidate cached counts
		}

		// A missing -wal or -journal would silently drop the app's newest data
		// (and a later write-back would erase it on the device), so failures here
		// are errors, and the copy is marked stale to force a full retry.
		if needWal {
			if err := s.client.ExecOutCat(deviceID, packageName, remotePath+"-wal", localPath+"-wal"); err != nil {
				entry.mainStat = remoteFileStat{}
				return nil, fmt.Errorf("failed to pull %s-wal: %w", remotePath, err)
			}
			entry.walStat = walStat
		} else if dropWal {
			_ = os.Remove(localPath + "-wal")
			entry.walStat = remoteFileStat{}
		}

		if needJournal {
			if err := s.client.ExecOutCat(deviceID, packageName, remotePath+"-journal", localPath+"-journal"); err != nil {
				entry.mainStat = remoteFileStat{}
				return nil, fmt.Errorf("failed to pull %s-journal: %w", remotePath, err)
			}
			entry.journalStat = journalStat
		} else if dropJournal {
			_ = os.Remove(localPath + "-journal")
			entry.journalStat = remoteFileStat{}
		}
	}

	entry.lastChecked = time.Now()
	return entry, nil
}

// ErrAppRunning is returned when a write is attempted while the app is running.
type ErrAppRunning struct{ PackageName string }

func (e ErrAppRunning) Error() string {
	return fmt.Sprintf("%s is running on the device. Close the app (or stop it from Android Studio) before editing its database: "+
		"VetroLog saves changes by replacing the database file, which would corrupt it while the app has it open.", e.PackageName)
}

// isAppProcessRunning reports whether any process of the app is alive,
// including secondary processes such as "com.example.app:service".
func (s *Service) isAppProcessRunning(deviceID, packageName string) bool {
	if out, err := s.client.RunDeviceShell(deviceID, "ps", "-A", "-o", "NAME"); err == nil && strings.Contains(out, "NAME") {
		for _, line := range strings.Split(out, "\n") {
			name := strings.TrimSpace(line)
			if name == packageName || strings.HasPrefix(name, packageName+":") {
				return true
			}
		}
		return false
	}
	// Older Android ps does not support -A/-o: fall back to the main process.
	return s.IsAppRunning(deviceID, packageName)
}

// applyWrite runs mutate against a freshly synced local copy of the database
// and installs the result on the device. If the change cannot be installed,
// the local copy is discarded so it cannot drift from the device.
func (s *Service) applyWrite(deviceID, packageName, remotePath string, mutate func(ctx context.Context, conn *sql.Conn) error) error {
	if s.isAppProcessRunning(deviceID, packageName) {
		return ErrAppRunning{PackageName: packageName}
	}

	entry, err := s.ensureDatabaseSynced(deviceID, packageName, remotePath, true)
	if err != nil {
		return err
	}

	// Hold the entry lock for the whole write so no sync or other write can
	// replace or reopen the local copy underneath it.
	entry.mu.Lock()
	defer entry.mu.Unlock()

	db, err := s.getOrOpenDB(entry.localPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}

	var before int64
	_ = conn.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before)

	if mutateErr := mutate(ctx, conn); mutateErr != nil {
		// A multi-statement input may have applied some statements before
		// failing; if anything changed, the copy no longer matches the device.
		var after int64
		_ = conn.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after)
		_ = conn.Close()
		if after != before {
			s.discardLocalCopyLocked(entry)
		}
		return mutateErr
	}

	writeErr := s.writeBack(ctx, conn, deviceID, packageName, remotePath, entry.localPath)
	_ = conn.Close()
	if writeErr != nil {
		s.discardLocalCopyLocked(entry)
		return fmt.Errorf("the change was not saved to the device: %w", writeErr)
	}

	// The device now holds exactly the local main file. Forget the old remote
	// stats so the next sync re-stats and adopts it without a re-download.
	entry.mainStat = remoteFileStat{}
	entry.walStat = remoteFileStat{}
	entry.shmStat = remoteFileStat{}
	entry.journalStat = remoteFileStat{}
	entry.lastChecked = time.Time{}
	entry.tableCounts = make(map[string]int64)
	return nil
}

// writeBack folds all local changes into the main file, verifies it, and
// installs it on the device via a temp file and an atomic rename.
func (s *Service) writeBack(ctx context.Context, conn *sql.Conn, deviceID, packageName, remotePath, localPath string) error {
	// For a WAL database, TRUNCATE copies every frame into the main file and
	// empties the -wal; it is a no-op returning (0, -1, -1) otherwise.
	var busy, logFrames, checkpointed int64
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint failed: %w", err)
	}
	if busy != 0 || logFrames != checkpointed {
		return fmt.Errorf("checkpoint incomplete (busy=%d, frames=%d, checkpointed=%d)", busy, logFrames, checkpointed)
	}

	var check string
	if err := conn.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil {
		return fmt.Errorf("integrity check failed: %w", err)
	}
	if check != "ok" {
		return fmt.Errorf("integrity check failed: %s", check)
	}

	fi, err := os.Stat(localPath)
	if err != nil {
		return err
	}

	tmpRemote := remotePath + ".vetrolog-tmp"
	if err := s.client.PushToSandbox(deviceID, packageName, localPath, tmpRemote); err != nil {
		_ = s.client.RemoveSandboxFile(deviceID, packageName, tmpRemote)
		return err
	}
	if err := s.client.ReplaceDatabase(deviceID, packageName, tmpRemote, remotePath, fi.Size()); err != nil {
		_ = s.client.RemoveSandboxFile(deviceID, packageName, tmpRemote)
		return err
	}
	return nil
}

// discardLocalCopyLocked deletes the cached copy so the next read re-pulls the
// device's real state. The caller must hold entry.mu.
func (s *Service) discardLocalCopyLocked(entry *dbCacheEntry) {
	s.closePoolDB(entry.localPath)
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(entry.localPath + suffix)
	}
	entry.mainStat = remoteFileStat{}
	entry.walStat = remoteFileStat{}
	entry.shmStat = remoteFileStat{}
	entry.journalStat = remoteFileStat{}
	entry.lastChecked = time.Time{}
	entry.tableCounts = make(map[string]int64)
}

// ListDevices discovers all USB and Wi-Fi ADB devices attached to the host.
func (s *Service) ListDevices() ([]Device, error) {
	out, err := s.client.Run("devices", "-l")
	if err != nil {
		return nil, err
	}

	var devices []Device
	lines := strings.Split(out, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "List of devices") || strings.HasPrefix(line, "*") {
			continue
		}

		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}

		id := parts[0]
		state := parts[1]

		dev := Device{
			ID:         id,
			State:      state,
			IsEmulator: strings.HasPrefix(id, "emulator-"),
		}

		for _, p := range parts[2:] {
			if strings.HasPrefix(p, "model:") {
				dev.Model = strings.TrimPrefix(p, "model:")
			} else if strings.HasPrefix(p, "product:") {
				dev.Product = strings.TrimPrefix(p, "product:")
			} else if strings.HasPrefix(p, "device:") {
				dev.Device = strings.TrimPrefix(p, "device:")
			} else if strings.HasPrefix(p, "transport_id:") {
				dev.TransportID = strings.TrimPrefix(p, "transport_id:")
			}
		}

		if dev.Model == "" {
			dev.Model = dev.Device
		}
		if dev.Model == "" {
			dev.Model = id
		}

		devices = append(devices, dev)
	}

	return devices, nil
}

// IsAppRunning checks if the specified package currently has an active PID on the device.
func (s *Service) IsAppRunning(deviceID, packageName string) bool {
	if deviceID == "" || !IsValidPackageName(packageName) {
		return false
	}
	out, err := s.client.RunDeviceShell(deviceID, "pidof", packageName)
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) != ""
}

// ListDebuggableApps scans third-party packages installed on the device that allow run-as and are currently running.
func (s *Service) ListDebuggableApps(deviceID string) ([]App, error) {
	var runningApps []App
	seen := make(map[string]bool)

	// 1. Instant check: inspect currently focused/foreground app in <100ms
	if focusOut, err := s.client.RunDevice(deviceID, "shell", "dumpsys window | grep -E 'mCurrentFocus|mFocusedApp'"); err == nil {
		for _, token := range strings.Fields(focusOut) {
			if strings.Contains(token, "/") {
				pkg := strings.Split(token, "/")[0]
				pkg = strings.TrimLeft(pkg, "{")
				if pkg != "" && !seen[pkg] && strings.Contains(pkg, ".") {
					if testOut, err := s.client.RunAs(deviceID, pkg, "id"); err == nil && strings.Contains(testOut, "uid=") {
						seen[pkg] = true
						runningApps = append(runningApps, App{
							PackageName:  pkg,
							IsDebuggable: true,
							DisplayName:  getDisplayName(pkg) + " (Active)",
							IsRunning:    true,
						})
						break
					}
				}
			}
		}
	}

	// 2. Fast batch check on device in a single subshell (~0.5s for all 3rd-party packages)
	// Only return apps that currently have an active running PID
	batchCmd := "for p in $(pm list packages -3 | cut -d: -f2); do if run-as $p id >/dev/null 2>&1; then pid=$(pidof $p 2>/dev/null); if [ -n \"$pid\" ]; then echo \"RUNNING:$p:$pid\"; fi; fi; done"
	if out, err := s.client.RunDevice(deviceID, "shell", batchCmd); err == nil {
		lines := strings.Split(out, "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "RUNNING:") {
				parts := strings.Split(strings.TrimPrefix(line, "RUNNING:"), ":")
				pkg := parts[0]
				pid := ""
				if len(parts) > 1 {
					pid = parts[1]
				}
				if pkg != "" && !seen[pkg] {
					seen[pkg] = true
					runningApps = append(runningApps, App{
						PackageName:  pkg,
						IsDebuggable: true,
						DisplayName:  getDisplayName(pkg) + " (Running)",
						IsRunning:    true,
						PID:          pid,
					})
				}
			}
		}
	}

	return runningApps, nil
}

func getDisplayName(pkg string) string {
	parts := strings.Split(pkg, ".")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}
	return pkg
}

// DiscoverDatabases finds SQLite databases and SharedPreferences XML files in the app sandbox.
func (s *Service) DiscoverDatabases(deviceID, packageName string) ([]DiscoveredDB, error) {
	var result []DiscoveredDB

	// Potential locations where SQLite databases live
	dirsToSearch := []struct {
		remoteDir string
		dbType    string
	}{
		{"databases", "sqlite"},
		{"app_flutter", "sqlite"}, // Standard location for Flutter sqflite
		{"shared_prefs", "shared_preferences"},
	}

	for _, d := range dirsToSearch {
		out, err := s.client.RunAs(deviceID, packageName, "ls", "-la", d.remoteDir)
		if err != nil || strings.Contains(out, "No such file") {
			continue
		}

		files := parseLsOutput(out)
		for _, f := range files {
			if strings.HasSuffix(f.name, "-journal") || strings.HasSuffix(f.name, "-wal") || strings.HasSuffix(f.name, "-shm") {
				continue // Skip SQLite auxiliary files
			}

			remoteFullPath := filepath.Join(d.remoteDir, f.name)

			if d.dbType == "sqlite" && (strings.HasSuffix(f.name, ".db") || strings.HasSuffix(f.name, ".sqlite") || strings.HasSuffix(f.name, ".sqlite3") || !strings.Contains(f.name, ".")) {
				entry, err := s.ensureDatabaseSynced(deviceID, packageName, remoteFullPath, false)
				if err != nil {
					continue
				}

				tables, _ := s.inspectSqliteTables(entry.localPath)
				result = append(result, DiscoveredDB{
					ID:        fmt.Sprintf("%s_%s", packageName, f.name),
					Name:      f.name,
					Type:      "sqlite",
					Path:      remoteFullPath,
					SizeBytes: f.size,
					UpdatedAt: time.Now().UnixMilli(),
					Tables:    tables,
				})
			} else if d.dbType == "shared_preferences" && strings.HasSuffix(f.name, ".xml") {
				entry, err := s.ensureDatabaseSynced(deviceID, packageName, remoteFullPath, false)
				if err != nil {
					continue
				}

				rowCount, _ := countSharedPrefsEntries(entry.localPath)
				tableMeta := TableMeta{
					Name:     "preferences",
					Type:     "table",
					RowCount: rowCount,
					Columns: []ColumnMeta{
						{Name: "key", Type: "TEXT", IsPrimaryKey: true},
						{Name: "type", Type: "TEXT"},
						{Name: "value", Type: "TEXT"},
					},
				}
				result = append(result, DiscoveredDB{
					ID:        fmt.Sprintf("%s_%s", packageName, f.name),
					Name:      f.name,
					Type:      "shared_preferences",
					Path:      remoteFullPath,
					SizeBytes: f.size,
					UpdatedAt: time.Now().UnixMilli(),
					Tables:    []TableMeta{tableMeta},
				})
			}
		}
	}

	return result, nil
}

func formatByteSize(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	} else if bytes < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(bytes)/1024.0)
	}
	return fmt.Sprintf("%.1f MB", float64(bytes)/(1024.0*1024.0))
}

// GetTableData reads rows from the target SQLite or SharedPreferences database.
func (s *Service) GetTableData(deviceID, packageName, remotePath, tableName string, page, pageSize int) (*TableDataResult, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}

	entry, err := s.ensureDatabaseSynced(deviceID, packageName, remotePath, false)
	if err != nil {
		return nil, err
	}
	localPath := entry.localPath
	fileName := filepath.Base(remotePath)

	// SharedPreferences XML handler
	if strings.HasSuffix(fileName, ".xml") {
		rows, total, err := parseSharedPrefsRows(localPath, page, pageSize)
		if err != nil {
			return nil, err
		}
		return &TableDataResult{
			DatabaseID:  fmt.Sprintf("%s_%s", packageName, fileName),
			TableName:   tableName,
			TotalRows:   total,
			Page:        page,
			PageSize:    pageSize,
			Columns: []ColumnMeta{
				{Name: "key", Type: "TEXT", IsPrimaryKey: true},
				{Name: "type", Type: "TEXT"},
				{Name: "value", Type: "TEXT"},
			},
			Rows:        rows,
			TableCounts: map[string]int64{"preferences": total},
		}, nil
	}

	// SQLite handler
	db, err := s.getOrOpenDB(localPath)
	if err != nil {
		return nil, fmt.Errorf("failed opening sqlite: %v", err)
	}

	// Get total row count for the requested table
	var totalRows int64
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM \"%s\"", escapeSqliteIdentifier(tableName))
	_ = db.QueryRow(countQuery).Scan(&totalRows)

	// Update active table count immediately
	entry.mu.Lock()
	if entry.tableCounts == nil {
		entry.tableCounts = make(map[string]int64)
	}
	entry.tableCounts[tableName] = totalRows

	// Asynchronously refresh other table counts in background if older than 60s
	if len(entry.tableCounts) <= 1 || time.Since(entry.countsTime) > 60*time.Second {
		entry.countsTime = time.Now()
		go func(bgLocalPath string) {
			bgDB, err := s.getOrOpenDB(bgLocalPath)
			if err != nil {
				return
			}
			tRows, err := bgDB.Query("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")
			if err != nil {
				return
			}
			defer tRows.Close()

			var tableNames []string
			for tRows.Next() {
				var tName string
				if err := tRows.Scan(&tName); err == nil && tName != tableName {
					tableNames = append(tableNames, tName)
				}
			}

			for _, tName := range tableNames {
				var count int64
				if err := bgDB.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM \"%s\"", escapeSqliteIdentifier(tName))).Scan(&count); err == nil {
					entry.mu.Lock()
					entry.tableCounts[tName] = count
					entry.mu.Unlock()
				}
			}
		}(localPath)
	}

	tableCountsCopy := make(map[string]int64, len(entry.tableCounts))
	for k, v := range entry.tableCounts {
		tableCountsCopy[k] = v
	}
	entry.mu.Unlock()

	// Get columns
	columns, err := s.getTableColumns(db, tableName)
	if err != nil {
		return nil, err
	}

	// Query paginated rows
	offset := (page - 1) * pageSize
	dataQuery := fmt.Sprintf("SELECT * FROM \"%s\" LIMIT %d OFFSET %d", escapeSqliteIdentifier(tableName), pageSize, offset)
	rows, err := db.Query(dataQuery)
	if err != nil {
		return nil, fmt.Errorf("failed querying table data: %v", err)
	}
	defer rows.Close()

	colNames, _ := rows.Columns()
	var resultRows []map[string]interface{}

	for rows.Next() {
		colPointers := make([]interface{}, len(colNames))
		colValues := make([]interface{}, len(colNames))
		for i := range colValues {
			colPointers[i] = &colValues[i]
		}

		if err := rows.Scan(colPointers...); err != nil {
			continue
		}

		rowMap := make(map[string]interface{})
		for i, colName := range colNames {
			val := colValues[i]
			if b, ok := val.([]byte); ok {
				if !utf8.Valid(b) {
					rowMap[colName] = fmt.Sprintf("[BLOB - %s]", formatByteSize(int64(len(b))))
				} else if len(b) > 4096 {
					rowMap[colName] = string(b[:4096]) + fmt.Sprintf(" ... [%s]", formatByteSize(int64(len(b))))
				} else {
					rowMap[colName] = string(b)
				}
			} else {
				rowMap[colName] = val
			}
		}
		resultRows = append(resultRows, rowMap)
	}

	return &TableDataResult{
		DatabaseID:  fmt.Sprintf("%s_%s", packageName, fileName),
		TableName:   tableName,
		TotalRows:   totalRows,
		Page:        page,
		PageSize:    pageSize,
		Columns:     columns,
		Rows:        resultRows,
		TableCounts: tableCountsCopy,
	}, nil
}

func (s *Service) syncAuxiliarySqliteFiles(deviceID, packageName, remotePath, localPath string) {
	// Maintained for backward compatibility; auxiliary files are now managed automatically by ensureDatabaseSynced
}

// ExecuteQuery runs a custom SQL query directly on the SQLite database and syncs mutations back.
func (s *Service) ExecuteQuery(deviceID, packageName, remotePath, sqlQuery string) (*QueryExecResult, error) {
	entry, err := s.ensureDatabaseSynced(deviceID, packageName, remotePath, false)
	if err != nil {
		return nil, err
	}
	localPath := entry.localPath

	db, err := s.getOrOpenDB(localPath)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	trimmed := strings.TrimSpace(sqlQuery)
	upper := strings.ToUpper(trimmed)
	isSelect := strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "PRAGMA") || strings.HasPrefix(upper, "EXPLAIN") ||
		// WITH … SELECT returns rows: running it through Exec would show nothing
		// and needlessly push the database back to the device.
		types.ClassifyStatement(trimmed).Kind == types.StmtRead

	if isSelect {
		queryToRun := sqlQuery
		defaultLimitApplied := false

		// Apply safe default limit of 100 rows for SELECT queries lacking an explicit LIMIT
		if strings.HasPrefix(upper, "SELECT") && !limitRegex.MatchString(trimmed) {
			cleanSQL := strings.TrimRight(trimmed, ";")
			queryToRun = fmt.Sprintf("SELECT * FROM (%s) LIMIT 100", cleanSQL)
			defaultLimitApplied = true
		}

		rows, err := db.Query(queryToRun)
		// If wrapped subquery fails for any dialect reasons, fallback to raw query
		if err != nil && defaultLimitApplied {
			rows, err = db.Query(sqlQuery)
		}

		elapsed := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			return &QueryExecResult{
				Query:      sqlQuery,
				Columns:    []string{},
				Rows:       []map[string]interface{}{},
				DurationMs: elapsed,
				Success:    false,
				Error:      err.Error(),
			}, nil
		}
		defer rows.Close()

		colNames, _ := rows.Columns()
		if colNames == nil {
			colNames = []string{}
		}
		resultRows := make([]map[string]interface{}, 0)

		for rows.Next() {
			if defaultLimitApplied && len(resultRows) >= 100 {
				break
			}
			colPointers := make([]interface{}, len(colNames))
			colValues := make([]interface{}, len(colNames))
			for i := range colValues {
				colPointers[i] = &colValues[i]
			}
			if err := rows.Scan(colPointers...); err == nil {
				rowMap := make(map[string]interface{})
				for i, colName := range colNames {
					val := colValues[i]
					if b, ok := val.([]byte); ok {
						if !utf8.Valid(b) {
							rowMap[colName] = fmt.Sprintf("[BLOB - %s]", formatByteSize(int64(len(b))))
						} else if len(b) > 4096 {
							rowMap[colName] = string(b[:4096]) + fmt.Sprintf(" ... [%s]", formatByteSize(int64(len(b))))
						} else {
							rowMap[colName] = string(b)
						}
					} else {
						rowMap[colName] = val
					}
				}
				resultRows = append(resultRows, rowMap)
			}
		}

		return &QueryExecResult{
			Query:               sqlQuery,
			Columns:             colNames,
			Rows:                resultRows,
			Affected:            int64(len(resultRows)),
			DurationMs:          elapsed,
			Success:             true,
			DefaultLimitApplied: defaultLimitApplied,
		}, nil
	}

	// Mutation query (INSERT, UPDATE, DELETE, etc.): applied to a fresh copy and
	// installed on the device; it only reports success once the device has it.
	var affected int64
	err = s.applyWrite(deviceID, packageName, remotePath, func(ctx context.Context, conn *sql.Conn) error {
		res, execErr := conn.ExecContext(ctx, sqlQuery)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	elapsed := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return &QueryExecResult{
			Query:      sqlQuery,
			Columns:    []string{},
			Rows:       []map[string]interface{}{},
			DurationMs: elapsed,
			Success:    false,
			Error:      err.Error(),
		}, nil
	}

	return &QueryExecResult{
		Query:      sqlQuery,
		Columns:    []string{},
		Rows:       []map[string]interface{}{},
		Affected:   affected,
		DurationMs: elapsed,
		Success:    true,
	}, nil
}

// UpdateRow updates a row in the SQLite database and syncs back to device.
func (s *Service) UpdateRow(deviceID, packageName, remotePath, tableName string, pk map[string]interface{}, values map[string]interface{}) error {
	var setClauses []string
	var args []interface{}
	for k, v := range values {
		setClauses = append(setClauses, fmt.Sprintf("\"%s\" = ?", escapeSqliteIdentifier(k)))
		args = append(args, v)
	}

	var whereClauses []string
	for k, v := range pk {
		whereClauses = append(whereClauses, fmt.Sprintf("\"%s\" = ?", escapeSqliteIdentifier(k)))
		args = append(args, v)
	}

	if len(setClauses) == 0 {
		return fmt.Errorf("no column values given to update")
	}
	if len(whereClauses) == 0 {
		return fmt.Errorf("no primary key given: refusing to update without a row key")
	}

	query := fmt.Sprintf("UPDATE \"%s\" SET %s WHERE %s", escapeSqliteIdentifier(tableName), strings.Join(setClauses, ", "), strings.Join(whereClauses, " AND "))
	return s.applyWrite(deviceID, packageName, remotePath, func(ctx context.Context, conn *sql.Conn) error {
		return execSingleRow(ctx, conn, query, args...)
	})
}

// DeleteRow deletes a row in the SQLite database and syncs back to device.
func (s *Service) DeleteRow(deviceID, packageName, remotePath, tableName string, pk map[string]interface{}) error {
	var whereClauses []string
	var args []interface{}
	for k, v := range pk {
		whereClauses = append(whereClauses, fmt.Sprintf("\"%s\" = ?", escapeSqliteIdentifier(k)))
		args = append(args, v)
	}

	if len(whereClauses) == 0 {
		return fmt.Errorf("no primary key given: refusing to delete without a row key")
	}

	query := fmt.Sprintf("DELETE FROM \"%s\" WHERE %s", escapeSqliteIdentifier(tableName), strings.Join(whereClauses, " AND "))
	return s.applyWrite(deviceID, packageName, remotePath, func(ctx context.Context, conn *sql.Conn) error {
		return execSingleRow(ctx, conn, query, args...)
	})
}

// execSingleRow runs a row-level UPDATE or DELETE in a transaction and commits
// only if it changed exactly one row. A key that matches nothing (the row was
// changed on the device) or several rows (the "key" is not unique) is refused
// and rolled back, so a grid edit can never touch rows the user did not see.
func execSingleRow(ctx context.Context, conn *sql.Conn, query string, args ...interface{}) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	switch {
	case n == 0:
		_ = tx.Rollback()
		return fmt.Errorf("no row matched the key; it may have been changed or deleted on the device. Refresh and try again")
	case n > 1:
		_ = tx.Rollback()
		return fmt.Errorf("the key matched %d rows, not one; nothing was changed. Edit rows only through a table's primary key", n)
	}
	return tx.Commit()
}

func (s *Service) getLocalCachePath(deviceID, packageName, fileName string) string {
	dir := filepath.Join(s.cacheDir, sanitize(deviceID), sanitize(packageName))
	_ = os.MkdirAll(dir, 0755)
	return filepath.Join(dir, sanitize(fileName))
}

func sanitize(in string) string {
	cleaned := filepath.Clean(in)
	cleaned = strings.TrimPrefix(cleaned, "/")
	cleaned = strings.TrimPrefix(cleaned, "\\")
	replacer := strings.NewReplacer("..", "", ":", "_", "/", "_", "\\", "_", "\x00", "")
	res := replacer.Replace(cleaned)
	if res == "" || res == "." {
		return "unnamed"
	}
	return res
}

func escapeSqliteIdentifier(id string) string {
	return strings.ReplaceAll(id, "\"", "\"\"")
}

func (s *Service) inspectSqliteTables(dbPath string) ([]TableMeta, error) {
	db, err := s.getOrOpenDB(dbPath)
	if err != nil {
		return nil, err
	}

	rows, err := db.Query("SELECT name, type FROM sqlite_master WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tables []TableMeta
	for rows.Next() {
		var name, tType string
		if err := rows.Scan(&name, &tType); err == nil {
			var rowCount int64
			_ = db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM \"%s\"", escapeSqliteIdentifier(name))).Scan(&rowCount)

			cols, _ := s.getTableColumns(db, name)
			tables = append(tables, TableMeta{
				Name:     name,
				Type:     tType,
				RowCount: rowCount,
				Columns:  cols,
			})
		}
	}

	return tables, nil
}

func (s *Service) getTableColumns(db *sql.DB, tableName string) ([]ColumnMeta, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(\"%s\")", tableName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cols []ColumnMeta
	for rows.Next() {
		var cid int
		var name, cType string
		var notNull, pk int
		var dfltValue interface{}

		if err := rows.Scan(&cid, &name, &cType, &notNull, &dfltValue, &pk); err == nil {
			cols = append(cols, ColumnMeta{
				Name:         name,
				Type:         cType,
				IsPrimaryKey: pk > 0,
				IsNullable:   notNull == 0,
			})
		}
	}
	return cols, nil
}

type fileInfo struct {
	name string
	size int64
}

func parseLsOutput(out string) []fileInfo {
	var files []fileInfo
	lines := strings.Split(out, "\n")
	for _, l := range lines {
		fields := strings.Fields(l)
		if len(fields) >= 8 {
			name := fields[len(fields)-1]
			if name == "." || name == ".." {
				continue
			}
			size, _ := strconv.ParseInt(fields[4], 10, 64)
			files = append(files, fileInfo{name: name, size: size})
		}
	}
	return files
}

func countSharedPrefsEntries(xmlPath string) (int64, error) {
	data, err := os.ReadFile(xmlPath)
	if err != nil {
		return 0, err
	}

	var parsed map[string]interface{}
	// Simple count of XML tags
	decoder := xml.NewDecoder(strings.NewReader(string(data)))
	var count int64
	for {
		t, err := decoder.Token()
		if err != nil {
			break
		}
		if se, ok := t.(xml.StartElement); ok {
			if se.Name.Local != "map" {
				count++
			}
		}
	}
	_ = parsed
	return count, nil
}

func parseSharedPrefsRows(xmlPath string, page, pageSize int) ([]map[string]interface{}, int64, error) {
	data, err := os.ReadFile(xmlPath)
	if err != nil {
		return nil, 0, err
	}

	decoder := xml.NewDecoder(strings.NewReader(string(data)))
	var allRows []map[string]interface{}

	for {
		t, err := decoder.Token()
		if err != nil {
			break
		}
		if se, ok := t.(xml.StartElement); ok {
			if se.Name.Local == "map" {
				continue
			}

			key := ""
			for _, attr := range se.Attr {
				if attr.Name.Local == "name" {
					key = attr.Value
					break
				}
			}

			val := ""
			if se.Name.Local == "string" {
				var content string
				_ = decoder.DecodeElement(&content, &se)
				val = content
			} else {
				for _, attr := range se.Attr {
					if attr.Name.Local == "value" {
						val = attr.Value
						break
					}
				}
			}

			allRows = append(allRows, map[string]interface{}{
				"key":   key,
				"type":  se.Name.Local,
				"value": val,
			})
		}
	}

	total := int64(len(allRows))
	start := (page - 1) * pageSize
	if start >= len(allRows) {
		return []map[string]interface{}{}, total, nil
	}
	end := start + pageSize
	if end > len(allRows) {
		end = len(allRows)
	}

	return allRows[start:end], total, nil
}

// ExplainQuery executes SQLite's EXPLAIN QUERY PLAN and builds an interactive operation tree.
func (s *Service) ExplainQuery(deviceID, packageName, remotePath, sqlQuery string) (*QueryPlanResult, error) {
	entry, err := s.ensureDatabaseSynced(deviceID, packageName, remotePath, false)
	if err != nil {
		return nil, err
	}
	localPath := entry.localPath

	db, err := s.getOrOpenDB(localPath)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	if info := types.ClassifyStatement(sqlQuery); !info.Explainable() {
		refused := types.ExplainRefusedResult(info)
		return &QueryPlanResult{Success: false, Error: refused.Error}, nil
	}
	explainSQL := fmt.Sprintf("EXPLAIN QUERY PLAN %s", strings.TrimRight(strings.TrimSpace(sqlQuery), ";"))
	rows, err := db.Query(explainSQL)
	elapsed := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return &QueryPlanResult{
			Success:    false,
			Error:      err.Error(),
			DurationMs: elapsed,
		}, nil
	}
	defer rows.Close()

	var rawNodes []PlanNode
	nodeMap := make(map[int]*PlanNode)
	hasFullScan := false
	hasTempBTree := false

	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			continue
		}

		op := "OTHER"
		cost := "info"
		tbl := ""
		idx := ""

		upper := strings.ToUpper(detail)
		if strings.HasPrefix(upper, "SCAN") {
			op = "SCAN"
			cost = "high"
			hasFullScan = true
			tbl = extractTableNameFromDetail(detail)
		} else if strings.HasPrefix(upper, "SEARCH") {
			op = "SEARCH"
			cost = "optimal"
			tbl = extractTableNameFromDetail(detail)
			idx = extractIndexNameFromDetail(detail)
		} else if strings.Contains(upper, "TEMP B-TREE") {
			op = "TEMP_BTREE"
			cost = "warning"
			hasTempBTree = true
		} else if strings.HasPrefix(upper, "COMPOUND") {
			op = "COMPOUND"
			cost = "info"
		}

		node := PlanNode{
			ID:        id,
			ParentID:  parent,
			Detail:    detail,
			Operation: op,
			Table:     tbl,
			IndexName: idx,
			CostAlert: cost,
			Children:  []PlanNode{},
		}
		rawNodes = append(rawNodes, node)
		nodeMap[id] = &node
	}

	// Build tree hierarchy
	var rootNodes []PlanNode
	for _, n := range rawNodes {
		if n.ParentID == 0 || nodeMap[n.ParentID] == nil {
			rootNodes = append(rootNodes, n)
		} else {
			p := nodeMap[n.ParentID]
			p.Children = append(p.Children, n)
		}
	}

	summary := "Query executed using existing indexes."
	if hasFullScan {
		summary = "Full table scan detected! Query traverses all rows linearly without an index."
	} else if hasTempBTree {
		summary = "Temporary B-Tree created for sorting or grouping. An index may improve performance."
	}

	return &QueryPlanResult{
		RawNodes:     rawNodes,
		RootNodes:    rootNodes,
		HasFullScan:  hasFullScan,
		HasTempBTree: hasTempBTree,
		Summary:      summary,
		DurationMs:   elapsed,
		Success:      true,
	}, nil
}

// SimulateQuery runs mutating queries in an isolated rollback transaction sandbox.
func (s *Service) SimulateQuery(deviceID, packageName, remotePath, sqlQuery string) (*SimulationResult, error) {
	entry, err := s.ensureDatabaseSynced(deviceID, packageName, remotePath, false)
	if err != nil {
		return nil, err
	}
	localPath := entry.localPath

	db, err := s.getOrOpenDB(localPath)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	info := types.ClassifyStatement(sqlQuery)

	// The local copy is what later gets pushed back to the device, so nothing
	// may persist in it. SQLite DDL is transactional: reads, DML and DDL run in
	// a transaction that is rolled back; anything else is refused.
	if info.Kind == types.StmtUnknown {
		elapsed := float64(time.Since(start).Microseconds()) / 1000.0
		r := types.UnsafeSimulationResult(sqlQuery, info, types.UnsafeSimulationReason(info, "SQLite"), elapsed)
		return &SimulationResult{Query: r.Query, IsMutation: r.IsMutation, DurationMs: r.DurationMs, Success: false, Error: r.Error}, nil
	}

	if info.Kind == types.StmtRead {
		tx, err := db.Begin()
		if err != nil {
			return nil, fmt.Errorf("failed to open sandbox transaction: %v", err)
		}
		defer tx.Rollback()

		rows, err := tx.Query(sqlQuery)
		elapsed := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			return &SimulationResult{
				Query:      sqlQuery,
				IsMutation: false,
				DurationMs: elapsed,
				Success:    false,
				Error:      err.Error(),
			}, nil
		}
		defer rows.Close()

		var count int64
		for rows.Next() {
			count++
		}
		return &SimulationResult{
			Query:        sqlQuery,
			IsMutation:   false,
			AffectedRows: count,
			DurationMs:   elapsed,
			Success:      true,
		}, nil
	}

	// For UPDATE or DELETE, attempt to capture preview of affected rows before executing
	var previewRows []map[string]interface{}
	if info.Verb == "UPDATE" || info.Verb == "DELETE" {
		tableName := extractTableNameFromMutation(info.Body)
		whereClause := extractWhereClause(info.Body)
		if tableName != "" {
			previewSQL := fmt.Sprintf("SELECT * FROM \"%s\"", tableName)
			if whereClause != "" {
				previewSQL += " " + whereClause
			}
			previewSQL += " LIMIT 20"

			pRows, err := db.Query(previewSQL)
			if err == nil {
				defer pRows.Close()
				colNames, _ := pRows.Columns()
				for pRows.Next() {
					colPointers := make([]interface{}, len(colNames))
					colValues := make([]interface{}, len(colNames))
					for i := range colValues {
						colPointers[i] = &colValues[i]
					}
					if err := pRows.Scan(colPointers...); err == nil {
						rowMap := make(map[string]interface{})
						for i, colName := range colNames {
							val := colValues[i]
							if b, ok := val.([]byte); ok {
								rowMap[colName] = string(b)
							} else {
								rowMap[colName] = val
							}
						}
						previewRows = append(previewRows, rowMap)
					}
				}
			}
		}
	}

	// Begin explicit transaction
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to open sandbox transaction: %v", err)
	}
	defer tx.Rollback() // Always rollback so no changes persist

	res, err := tx.Exec(sqlQuery)
	elapsed := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return &SimulationResult{
			Query:        sqlQuery,
			IsMutation:   true,
			AffectedRows: 0,
			DurationMs:   elapsed,
			Success:      false,
			Error:        err.Error(),
		}, nil
	}

	affected, _ := res.RowsAffected()

	// Rollback explicitly
	_ = tx.Rollback()

	return &SimulationResult{
		Query:        sqlQuery,
		IsMutation:   true,
		AffectedRows: affected,
		PreviewRows:  previewRows,
		DurationMs:   elapsed,
		Success:      true,
	}, nil
}

// GetDatabaseSchemaExtended fetches full metadata including columns, foreign keys, and indexes for all tables.
func (s *Service) GetDatabaseSchemaExtended(deviceID, packageName, remotePath string) (*ExtendedSchemaResult, error) {
	entry, err := s.ensureDatabaseSynced(deviceID, packageName, remotePath, false)
	if err != nil {
		return nil, err
	}
	localPath := entry.localPath
	fileName := filepath.Base(remotePath)

	db, err := s.getOrOpenDB(localPath)
	if err != nil {
		return nil, err
	}

	tableRows, err := db.Query("SELECT name, type FROM sqlite_master WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	type tableBasic struct {
		name  string
		tType string
	}
	var tables []tableBasic
	for tableRows.Next() {
		var tb tableBasic
		if err := tableRows.Scan(&tb.name, &tb.tType); err == nil {
			tables = append(tables, tb)
		}
	}
	_ = tableRows.Close()

	entry.mu.RLock()
	cachedCounts := make(map[string]int64, len(entry.tableCounts))
	for k, v := range entry.tableCounts {
		cachedCounts[k] = v
	}
	entry.mu.RUnlock()

	var extendedTables []ExtendedTableSchema
	for _, t := range tables {
		rowCount := cachedCounts[t.name]
		cols, _ := s.getTableColumns(db, t.name)
		fks, _ := s.getTableForeignKeys(db, t.name)
		idxs, _ := s.getTableIndexes(db, t.name)

		extendedTables = append(extendedTables, ExtendedTableSchema{
			Name:        t.name,
			Type:        t.tType,
			RowCount:    rowCount,
			Columns:     cols,
			ForeignKeys: fks,
			Indexes:     idxs,
		})
	}

	return &ExtendedSchemaResult{
		DatabaseID: fmt.Sprintf("%s_%s", packageName, fileName),
		Tables:     extendedTables,
	}, nil
}

// CreateIndex executes a CREATE INDEX DDL statement and syncs back to the mobile device.
func (s *Service) CreateIndex(deviceID, packageName, remotePath, indexSql string) error {
	return s.applyWrite(deviceID, packageName, remotePath, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, indexSql)
		return err
	})
}

func (s *Service) getTableForeignKeys(db *sql.DB, tableName string) ([]ForeignKeyMeta, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA foreign_key_list(\"%s\")", tableName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var fks []ForeignKeyMeta
	for rows.Next() {
		var id, seq int
		var toTable, fromCol, toCol, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &toTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err == nil {
			fks = append(fks, ForeignKeyMeta{
				ID:       id,
				Seq:      seq,
				ToTable:  toTable,
				FromCol:  fromCol,
				ToCol:    toCol,
				OnUpdate: onUpdate,
				OnDelete: onDelete,
			})
		}
	}
	return fks, nil
}

func (s *Service) getTableIndexes(db *sql.DB, tableName string) ([]IndexMeta, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA index_list(\"%s\")", tableName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var indexes []IndexMeta
	for rows.Next() {
		var seq int
		var name, origin string
		var unique, partial int
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err == nil {
			// Query columns in this index
			cols := []string{}
			infoRows, err := db.Query(fmt.Sprintf("PRAGMA index_info(\"%s\")", name))
			if err == nil {
				for infoRows.Next() {
					var seqno, cid int
					var cName string
					if err := infoRows.Scan(&seqno, &cid, &cName); err == nil {
						cols = append(cols, cName)
					}
				}
				infoRows.Close()
			}

			indexes = append(indexes, IndexMeta{
				Seq:     seq,
				Name:    name,
				Unique:  unique > 0,
				Origin:  origin,
				Partial: partial > 0,
				Columns: cols,
			})
		}
	}
	return indexes, nil
}

func extractTableNameFromDetail(detail string) string {
	parts := strings.Fields(detail)
	for i, p := range parts {
		if strings.EqualFold(p, "TABLE") && i+1 < len(parts) {
			tbl := parts[i+1]
			tbl = strings.Trim(tbl, "\"';,")
			return tbl
		}
	}
	return ""
}

func extractIndexNameFromDetail(detail string) string {
	parts := strings.Fields(detail)
	for i, p := range parts {
		if strings.EqualFold(p, "INDEX") && i+1 < len(parts) {
			idx := parts[i+1]
			idx = strings.Trim(idx, "\"';,()")
			return idx
		}
	}
	return ""
}

func extractTableNameFromMutation(sql string) string {
	parts := strings.Fields(sql)
	if len(parts) < 2 {
		return ""
	}
	upper := strings.ToUpper(parts[0])
	if upper == "UPDATE" {
		return strings.Trim(parts[1], "\"`';")
	}
	if upper == "DELETE" && len(parts) >= 3 && strings.ToUpper(parts[1]) == "FROM" {
		return strings.Trim(parts[2], "\"`';")
	}
	return ""
}

func extractWhereClause(sql string) string {
	upper := strings.ToUpper(sql)
	idx := strings.Index(upper, "WHERE")
	if idx != -1 {
		return strings.TrimRight(strings.TrimSpace(sql[idx:]), ";")
	}
	return ""
}


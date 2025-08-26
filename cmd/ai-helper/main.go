package main

import (
	"book-expert/internal/config"
	"book-expert/internal/logging"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LintCategory represents the type of linting issue
type LintCategory int

const (
	// Security indicates a security-related issue
	Security LintCategory = iota
	// Style indicates a code style issue
	Style
	// Performance indicates a performance-related issue
	Performance
	// Usage indicates a code usage issue
	Usage
)

func (c LintCategory) String() string {
	categories := []string{"Security", "Style", "Performance", "Usage"}
	return categories[c]
}

// Issue represents a single linting issue found by a tool
type Issue struct {
	Category    LintCategory `json:"category"`
	Severity    string       `json:"severity"`
	File        string       `json:"file"`
	Line        int          `json:"line,omitempty"`
	Description string       `json:"description"`
	Tool        string       `json:"tool"`
	AIAnalysis  string       `json:"ai_analysis,omitempty"`
}

// LintReport contains the results of a linting analysis
type LintReport struct {
	Issues        []Issue       `json:"issues"`
	FilesAnalyzed int           `json:"files_analyzed"`
	StartTime     time.Time     `json:"start_time"`
	EndTime       time.Time     `json:"end_time"`
	Config        config.Config `json:"config"`
	LogFile       string        `json:"log_file"`
	logger        *logging.Logger
	mutex         sync.Mutex
}

func (r *LintReport) log(format string, args ...any) {
	if r.logger != nil {
		r.logger.Info(format, args...)
	}
}

// AddIssue adds a linting issue to the report in a thread-safe manner
func (r *LintReport) AddIssue(issue Issue) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.Issues = append(r.Issues, issue)
	if r.logger != nil {
		r.logger.Info("Added issue: %s:%d - %s (%s)", issue.File, issue.Line, issue.Description, issue.Tool)
	}
}

// ToolRunner represents a linting tool that can be executed
type ToolRunner struct {
	Name      string
	Category  LintCategory
	FileTypes []string
	Available bool
	RunFunc   func(context.Context, []string, *LintReport, *logging.Logger) string
}

func main() {
	// Parse command line flags
	var fileTypes string
	var timeout int
	var maxAIFiles int
	var aiTimeout int
	var analyzeAllFiles bool
	var skipAI bool
	var aiModel string
	var singleFile string
	flag.StringVar(&fileTypes, "types", "", "Comma-separated list of file types to analyze (go,python,shell,js,ts,rust,c)")
	flag.StringVar(&fileTypes, "type", "", "Alias for -types (singular form)")
	flag.IntVar(&timeout, "timeout", 300, "Timeout in seconds for the entire analysis")
	flag.IntVar(&maxAIFiles, "ai-files", 0, "Maximum number of files to analyze with AI (0 = all files)")
	flag.IntVar(&aiTimeout, "ai-timeout", 30, "Timeout in seconds per AI analysis")
	flag.BoolVar(&analyzeAllFiles, "ai-all", true, "Analyze ALL files with AI (default: true, use -ai-all=false to disable)")
	flag.BoolVar(&skipAI, "no-ai", false, "Skip AI analysis entirely")
	flag.StringVar(&aiModel, "ai-model", "", "Specific AI model to use (gemini, grok, cerebras, or 'all' for all available)")
	flag.StringVar(&singleFile, "file", "", "Analyze a single file (alternative to positional argument)")
	flag.Parse()

	// Check for single file argument (either as flag or positional)
	if singleFile == "" && len(flag.Args()) > 0 {
		// Check if the first argument is a file path (not a file type)
		firstArg := flag.Args()[0]
		if !isFileType(firstArg) && isFile(firstArg) {
			singleFile = firstArg
		} else if fileTypes == "" {
			// If it's not a file, treat it as file types (backward compatibility)
			fileTypes = strings.Join(flag.Args(), ",")
		}
	}

	// If single file is specified, analyze only that file
	if singleFile != "" {
		analyzeSingleFile(singleFile, timeout, skipAI, aiModel)
		return
	}

	// If no -types/-type flag provided, check for positional arguments
	if fileTypes == "" && len(flag.Args()) > 0 {
		fileTypes = strings.Join(flag.Args(), ",")
	}

	report := &LintReport{
		StartTime: time.Now(),
		Issues:    make([]Issue, 0),
	}

	// Setup logging
	logDir := "logs"
	if err := os.MkdirAll(logDir, 0750); err != nil {
		fmt.Printf("Error: Could not create logs directory: %v\n", err)
		return
	}

	// Generate log filename based on file types
	var logFileName string
	if fileTypes != "" {
		// Specific file types specified - include in filename
		logFileName = fmt.Sprintf("lint_report_%s_%s.log", fileTypes, report.StartTime.Format("20060102_150405"))
	} else {
		// No specific types - general report
		logFileName = fmt.Sprintf("lint_report_all_%s.log", report.StartTime.Format("20060102_150405"))
	}
	report.LogFile = filepath.Join(logDir, logFileName)
	logger, err := logging.New(logDir, logFileName)
	if err != nil {
		fmt.Printf("Error: Could not setup logging: %v\n", err)
		return
	}
	report.logger = logger

	defer func() {
		// Ensure final report is generated even if interrupted
		if report.EndTime.IsZero() {
			report.EndTime = time.Now()
			generateFinalReport(report)
		}
		if closeErr := logger.Close(); closeErr != nil {
			logger.Error("Error closing logger: %v", closeErr)
		}
	}()

	report.log("=== COMPREHENSIVE LINT ANALYSIS WITH AI ===")
	report.log("Started at: %s", report.StartTime.Format("2006-01-02 15:04:05"))
	fmt.Printf("Comprehensive lint analysis started. Check log: %s\n", report.LogFile)

	// Load configuration
	cfg, err := config.Load("project.toml")
	if err != nil {
		report.log("Warning: Could not load project.toml: %v", err)
		cfg = getDefaultConfig()
	}
	report.Config = cfg

	report.log("Configuration loaded - excluding directories: %v", cfg.Linting.ExcludeDirs)
	report.log("Configuration loaded - excluding patterns: %v", cfg.Linting.ExcludePatterns)

	// Discover files
	files, err := discoverFiles(cfg.Linting.ExcludeDirs, cfg.Linting.ExcludePatterns)
	if err != nil {
		report.log("Error discovering files: %v", err)
		return
	}
	report.FilesAnalyzed = getTotalFileCount(files)
	report.log("Files to analyze: %d", report.FilesAnalyzed)
	logFilesSummary(files, report.logger)

	// If no specific file types specified, generate separate reports per file type
	if fileTypes == "" {
		generateReportsPerFileType(files, cfg, logger, timeout, skipAI, analyzeAllFiles, aiModel)
		return
	}

	// Setup tool runners
	toolRunners := setupToolRunners()

	// Filter tool runners and files based on specified file types
	if fileTypes != "" {
		allowedTypes := strings.Split(fileTypes, ",")
		var filteredRunners []ToolRunner
		var filteredFiles []string

		// Filter runners
		for _, runner := range toolRunners {
			for _, allowedType := range allowedTypes {
				for _, runnerType := range runner.FileTypes {
					if runnerType == allowedType {
						filteredRunners = append(filteredRunners, runner)
						goto nextRunner
					}
				}
			}
		nextRunner:
		}
		toolRunners = filteredRunners

		// Filter files to only include specified types
		for _, allowedType := range allowedTypes {
			if fileList, exists := files[allowedType]; exists {
				filteredFiles = append(filteredFiles, fileList...)
			}
		}

		// Update files map to only include specified types
		newFiles := make(map[string][]string)
		for _, allowedType := range allowedTypes {
			if fileList, exists := files[allowedType]; exists {
				newFiles[allowedType] = fileList
			}
		}
		files = newFiles

		report.FilesAnalyzed = len(filteredFiles)
		report.log("Filtered to %d files of specified types: %s", len(filteredFiles), fileTypes)
	}

	// Run all linting tools concurrently
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()

	for _, runner := range toolRunners {
		if !runner.Available {
			report.log("Skipping %s - not available", runner.Name)
			continue
		}

		relevantFiles := getRelevantFiles(files, runner.FileTypes)
		if len(relevantFiles) == 0 {
			report.log("Skipping %s - no relevant files", runner.Name)
			continue
		}

		wg.Add(1)
		go func(runner ToolRunner, files []string) {
			defer wg.Done()
			report.log("Running %s analysis...", runner.Name)

			// Run the tool
			output := runner.RunFunc(ctx, files, report, logger)

			if output != "" {
				report.log("=== %s OUTPUT ===", strings.ToUpper(runner.Name))
				report.log("%s", output)
			} else {
				report.log("=== %s OUTPUT ===", strings.ToUpper(runner.Name))
				report.log("No output from tool")
			}
		}(runner, relevantFiles)
	}

	wg.Wait()

	// Run AI analysis on files that were analyzed (unless explicitly skipped)
	if !skipAI {
		logger.Info("Starting AI analysis...")
		runAIAnalysis(report, logger, files, analyzeAllFiles, aiModel)
		logger.Info("AI analysis completed (some tools may have failed due to API limits)")
	} else {
		logger.Info("Skipping AI analysis due to -no-ai flag")
	}

	// Generate final report
	report.EndTime = time.Now()
	generateFinalReport(report)
	fmt.Printf("\nLint analysis complete. Detailed report: %s\n", report.LogFile)
}

// isFileType checks if a string represents a file type
func isFileType(s string) bool {
	fileTypes := []string{"go", "python", "shell", "js", "ts", "rust", "c", "cpp", "h", "hpp", "java", "kt", "scala", "php", "rb", "pl", "sh", "bash", "zsh", "fish", "ps1", "bat", "cmd", "yml", "yaml", "json", "xml", "html", "css", "scss", "sass", "md", "txt", "toml", "ini", "cfg", "conf"}
	return slices.Contains(fileTypes, strings.ToLower(s))
}

// isFile checks if a path exists and is a file
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// analyzeSingleFile analyzes a single file with all relevant tools
func analyzeSingleFile(filePath string, timeout int, skipAI bool, aiModel string) {
	// Validate file exists
	if !isFile(filePath) {
		fmt.Printf("Error: File does not exist: %s\n", filePath)
		os.Exit(1)
	}

	// Determine file type from extension
	ext := strings.ToLower(filepath.Ext(filePath))
	var fileType string
	switch ext {
	case ".go":
		fileType = "go"
	case ".py":
		fileType = "python"
	case ".sh", ".bash", ".zsh", ".fish":
		fileType = "shell"
	case ".js":
		fileType = "js"
	case ".ts":
		fileType = "ts"
	case ".rs":
		fileType = "rust"
	case ".c":
		fileType = "c"
	default:
		fileType = "unknown"
	}

	// Create a files map with just this file
	files := map[string][]string{
		fileType: {filePath},
	}

	// Setup report
	report := &LintReport{
		StartTime: time.Now(),
		Issues:    make([]Issue, 0),
	}

	// Setup logging
	logDir := "logs"
	if err := os.MkdirAll(logDir, 0750); err != nil {
		fmt.Printf("Error: Could not create logs directory: %v\n", err)
		return
	}

	logFileName := fmt.Sprintf("lint_report_single_%s_%s.log", filepath.Base(filePath), report.StartTime.Format("20060102_150405"))
	report.LogFile = filepath.Join(logDir, logFileName)
	logger, err := logging.New(logDir, logFileName)
	if err != nil {
		fmt.Printf("Error: Could not setup logging: %v\n", err)
		return
	}
	report.logger = logger

	defer func() {
		if report.EndTime.IsZero() {
			report.EndTime = time.Now()
			generateFinalReport(report)
		}
		if closeErr := logger.Close(); closeErr != nil {
			logger.Error("Error closing logger: %v", closeErr)
		}
	}()

	report.log("=== SINGLE FILE LINT ANALYSIS ===")
	report.log("File: %s", filePath)
	report.log("Type: %s", fileType)
	report.log("Started at: %s", report.StartTime.Format("2006-01-02 15:04:05"))
	fmt.Printf("Analyzing single file: %s\n", filePath)

	// Load configuration
	cfg, err := config.Load("project.toml")
	if err != nil {
		report.log("Warning: Could not load project.toml: %v", err)
		cfg = getDefaultConfig()
	}
	report.Config = cfg

	report.FilesAnalyzed = 1
	report.log("Analyzing 1 file of type: %s", fileType)

	// Setup tool runners
	toolRunners := setupToolRunners()

	// Filter runners for this file type
	var relevantRunners []ToolRunner
	for _, runner := range toolRunners {
		for _, runnerType := range runner.FileTypes {
			if runnerType == fileType {
				relevantRunners = append(relevantRunners, runner)
				break
			}
		}
	}

	// Run relevant tools
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()

	for _, runner := range relevantRunners {
		if !runner.Available {
			report.log("Skipping %s - not available", runner.Name)
			continue
		}

		wg.Add(1)
		go func(runner ToolRunner) {
			defer wg.Done()
			report.log("Running %s analysis on %s...", runner.Name, filePath)

			output := runner.RunFunc(ctx, []string{filePath}, report, logger)

			if output != "" {
				report.log("=== %s OUTPUT ===", strings.ToUpper(runner.Name))
				report.log("%s", output)
			} else {
				report.log("=== %s OUTPUT ===", strings.ToUpper(runner.Name))
				report.log("No output from tool")
			}
		}(runner)
	}

	wg.Wait()

	// Run AI analysis if not skipped
	if !skipAI {
		logger.Info("Starting AI analysis on single file...")
		runAIAnalysis(report, logger, files, false, aiModel) // analyzeAllFiles = false for single file
		logger.Info("AI analysis completed")
	} else {
		logger.Info("Skipping AI analysis due to -no-ai flag")
	}

	// Generate final report
	report.EndTime = time.Now()
	generateFinalReport(report)
	fmt.Printf("\nSingle file analysis complete. Detailed report: %s\n", report.LogFile)
}

func getDefaultConfig() config.Config {
	var cfg config.Config
	// Use the actual project.toml configuration instead of hardcoded defaults
	// The config.Load() function in analyzeSingleFile and main() will handle this
	cfg.Linting.ExcludeDirs = []string{".git", "node_modules", "vendor", "venv", ".venv", "__pycache__", "target", ".idea", ".vscode", "OuteTTS-0.4.2", "examples", ".pytest_cache", "dist", "build"}
	cfg.Linting.ExcludePatterns = []string{"*.tmp", "*.temp", "*.bak", "*.old", "*.orig", "*~", "*.swp", ".DS_Store"}
	cfg.Linting.Security.Enabled = true
	cfg.Linting.Style.Enabled = true
	cfg.Linting.Performance.Enabled = true
	cfg.Linting.Usage.Enabled = true
	cfg.Linting.AIAnalysis.Enabled = true
	cfg.Linting.AIAnalysis.MaxFiles = 0 // 0 means no limit - analyze all files
	cfg.Linting.AIAnalysis.TimeoutSeconds = 30
	return cfg
}

func discoverFiles(excludeDirs, excludePatterns []string) (map[string][]string, error) {
	files := make(map[string][]string)
	excludeDirSet := make(map[string]bool)
	for _, dir := range excludeDirs {
		excludeDirSet[dir] = true
	}

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}

		// Convert path to use forward slashes for consistent comparison
		normalizedPath := filepath.ToSlash(path)

		// Skip excluded directories and any files within them
		if d.IsDir() {
			dirName := d.Name()
			if excludeDirSet[dirName] {
				return fs.SkipDir
			}
		}

		// Skip files in any excluded directory path (check full path)
		for part := range strings.SplitSeq(normalizedPath, "/") {
			if excludeDirSet[part] {
				return nil
			}
		}

		// Skip if not a regular file
		if !d.Type().IsRegular() {
			return nil
		}

		// Skip excluded patterns
		baseName := filepath.Base(path)
		for _, pattern := range excludePatterns {
			if matched, _ := filepath.Match(pattern, baseName); matched {
				return nil
			}
		}

		// Only include files with specific extensions we care about
		ext := strings.ToLower(filepath.Ext(path))
		switch ext {
		case ".go":
			files["go"] = append(files["go"], path)
		case ".py":
			files["python"] = append(files["python"], path)
		case ".sh", ".bash", ".zsh":
			files["shell"] = append(files["shell"], path)
		case ".md", ".txt", ".toml", ".yaml", ".yml", ".json":
			// Include config and documentation files
			files["config"] = append(files["config"], path)
		}
		return nil
	})

	// Sort files for consistent output
	for key := range files {
		sort.Strings(files[key])
	}

	return files, err
}

func getTotalFileCount(files map[string][]string) int {
	total := 0
	for _, fileList := range files {
		total += len(fileList)
	}
	return total
}

func logFilesSummary(files map[string][]string, logger *logging.Logger) {
	logger.Info("Files by type:")
	for fileType, fileList := range files {
		if len(fileList) > 0 {
			logger.Info(" %-12s: %d files", fileType, len(fileList))
		}
	}
}

func getRelevantFiles(files map[string][]string, fileTypes []string) []string {
	var result []string
	for _, fileType := range fileTypes {
		if fileList, exists := files[fileType]; exists {
			result = append(result, fileList...)
		}
	}
	return result
}

func setupToolRunners() []ToolRunner {
	return []ToolRunner{
		// Security Tools
		{Name: "gosec", Category: Security, FileTypes: []string{"go"}, Available: isToolAvailable("gosec"), RunFunc: runGosec},
		{Name: "bandit", Category: Security, FileTypes: []string{"python"}, Available: isToolAvailable("bandit"), RunFunc: runBandit},
		{Name: "gitleaks", Category: Security, FileTypes: []string{"all"}, Available: isToolAvailable("gitleaks"), RunFunc: runGitleaks},
		{Name: "git-secrets", Category: Security, FileTypes: []string{"all"}, Available: isToolAvailable("git-secrets"), RunFunc: runGitSecrets},
		{Name: "safety", Category: Security, FileTypes: []string{"python"}, Available: isToolAvailable("safety"), RunFunc: runSafety}, // Temporarily disabled - too slow
		{Name: "semgrep", Category: Security, FileTypes: []string{"all"}, Available: isToolAvailable("semgrep"), RunFunc: runSemgrep},
		{Name: "trufflehog", Category: Security, FileTypes: []string{"all"}, Available: isToolAvailable("trufflehog"), RunFunc: runTrufflehog},

		// Style Tools
		{Name: "gofmt", Category: Style, FileTypes: []string{"go"}, Available: isToolAvailable("gofmt"), RunFunc: runGofmt},
		{Name: "golangci-lint", Category: Style, FileTypes: []string{"go"}, Available: isToolAvailable("golangci-lint"), RunFunc: runGolangciLint},
		{Name: "staticcheck", Category: Style, FileTypes: []string{"go"}, Available: isToolAvailable("staticcheck"), RunFunc: runStaticcheck},
		{Name: "golint", Category: Style, FileTypes: []string{"go"}, Available: isToolAvailable("golint"), RunFunc: runGolint},
		{Name: "go vet", Category: Style, FileTypes: []string{"go"}, Available: isToolAvailable("go"), RunFunc: runGoVet},
		{Name: "ruff", Category: Style, FileTypes: []string{"python"}, Available: isToolAvailable("ruff"), RunFunc: runRuff},
		{Name: "black", Category: Style, FileTypes: []string{"python"}, Available: isToolAvailable("black"), RunFunc: runBlack},
		{Name: "flake8", Category: Style, FileTypes: []string{"python"}, Available: isToolAvailable("flake8"), RunFunc: runFlake8}, // Temporarily disabled - too slow
		{Name: "pycodestyle", Category: Style, FileTypes: []string{"python"}, Available: isToolAvailable("pycodestyle"), RunFunc: runPycodestyle},
		{Name: "pylint", Category: Style, FileTypes: []string{"python"}, Available: isToolAvailable("pylint"), RunFunc: runPylint}, // Temporarily disabled - too slow
		{Name: "wemake-python-styleguide", Category: Style, FileTypes: []string{"python"}, Available: isToolAvailable("wemake-python-styleguide"), RunFunc: runWemakePythonStyleguide},
		{Name: "yala", Category: Style, FileTypes: []string{"python"}, Available: isToolAvailable("yala"), RunFunc: runYala},
		{Name: "shellcheck", Category: Style, FileTypes: []string{"shell"}, Available: isToolAvailable("shellcheck"), RunFunc: runShellcheck},
		{Name: "shfmt", Category: Style, FileTypes: []string{"shell"}, Available: isToolAvailable("shfmt"), RunFunc: runShfmt},

		// Language Agnostic Tools
		{Name: "commitlint", Category: Style, FileTypes: []string{"all"}, Available: isToolAvailable("commitlint"), RunFunc: runCommitlint},
		{Name: "mega-linter", Category: Style, FileTypes: []string{"all"}, Available: isToolAvailable("mega-linter-runner"), RunFunc: runMegaLinter},

		// Usage Tools
		{Name: "fdupes", Category: Usage, FileTypes: []string{"all"}, Available: isToolAvailable("fdupes"), RunFunc: runFdupes},
	}
}

func isToolAvailable(tool string) bool {
	_, err := exec.LookPath(tool)
	return err == nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func generateReportsPerFileType(files map[string][]string, cfg config.Config, logger *logging.Logger, timeout int, skipAI bool, analyzeAllFiles bool, aiModel string) {
	// Create a shared report for AI analysis
	sharedReport := &LintReport{
		StartTime: time.Now(),
		Config:    cfg,
		logger:    logger,
	}
	// Generate separate reports for each file type that has files
	for fileType, fileList := range files {
		if len(fileList) == 0 {
			continue
		}

		logger.Info("=== GENERATING REPORT FOR %s FILES ===", strings.ToUpper(fileType))

		// Create a new report for this file type
		report := &LintReport{
			StartTime: time.Now(),
			Issues:    make([]Issue, 0),
			Config:    cfg,
		}

		// Setup logging for this file type
		logDir := "logs"
		logFileName := fmt.Sprintf("lint_report_%s_%s.log", fileType, report.StartTime.Format("20060102_150405"))
		report.LogFile = filepath.Join(logDir, logFileName)
		reportLogger, err := logging.New(logDir, logFileName)
		if err != nil {
			logger.Error("Error creating logger for %s: %v", fileType, err)
			continue
		}
		report.logger = reportLogger

		defer func() {
			if closeErr := reportLogger.Close(); closeErr != nil {
				logger.Error("Error closing logger for %s: %v", fileType, closeErr)
			}
		}()

		report.log("=== LINT ANALYSIS FOR %s FILES ===", strings.ToUpper(fileType))
		report.log("Started at: %s", report.StartTime.Format("2006-01-02 15:04:05"))
		report.log("Files to analyze: %d", len(fileList))

		// Setup tool runners for this file type
		toolRunners := setupToolRunners()

		// Filter tool runners to only those that support this file type
		var relevantRunners []ToolRunner
		for _, runner := range toolRunners {
			if slices.Contains(runner.FileTypes, fileType) {
				relevantRunners = append(relevantRunners, runner)
			}
		}

		// Run linting tools for this file type
		var wg sync.WaitGroup
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
		defer cancel()

		for _, runner := range relevantRunners {
			if !runner.Available {
				report.log("Skipping %s - not available", runner.Name)
				continue
			}

			wg.Add(1)
			go func(runner ToolRunner) {
				defer wg.Done()
				report.log("Running %s analysis...", runner.Name)

				// Run the tool
				output := runner.RunFunc(ctx, fileList, report, reportLogger)
				if output != "" {
					report.log("=== %s OUTPUT ===", strings.ToUpper(runner.Name))
					report.log("%s", output)
				}
			}(runner)
		}

		wg.Wait()

		// Generate final report for this file type
		report.EndTime = time.Now()
		generateFinalReport(report)

		logger.Info("Completed %s analysis - %d issues found", fileType, len(report.Issues))
	}

	logger.Info("=== ALL FILE TYPE REPORTS COMPLETED ===")

	// Run AI analysis on ALL files after all linting is complete (unless explicitly skipped)
	if !skipAI {
		logger.Info("=== STARTING AI ANALYSIS ON ALL FILES ===")
		runAIAnalysis(sharedReport, logger, files, analyzeAllFiles, aiModel)
	} else {
		logger.Info("Skipping AI analysis due to -no-ai flag")
	}
}

func runAIAnalysis(report *LintReport, logger *logging.Logger, files map[string][]string, analyzeAllFiles bool, aiModel string) {
	// Check if AI analysis is enabled in config
	if !report.Config.Linting.AIAnalysis.Enabled {
		logger.Info("AI analysis disabled in config - skipping")
		return
	}

	// Check if AI tools are available
	geminiAvailable := fileExists("./bin/gemini-analyzer")
	grokAvailable := fileExists("./bin/grok-analyzer")
	cerebrasAvailable := fileExists("./bin/cerebras-analyzer")

	logger.Info("AI tools available: gemini=%t, grok=%t, cerebras=%t", geminiAvailable, grokAvailable, cerebrasAvailable)

	// Select which AI tools to use based on the aiModel parameter
	if aiModel != "" {
		switch strings.ToLower(aiModel) {
		case "gemini":
			grokAvailable = false
			cerebrasAvailable = false
			logger.Info("Using only Gemini AI model")
		case "grok":
			geminiAvailable = false
			cerebrasAvailable = false
			logger.Info("Using only Grok AI model")
		case "cerebras":
			geminiAvailable = false
			grokAvailable = false
			logger.Info("Using only Cerebras AI model")
		case "all":
			logger.Info("Using all available AI models")
		default:
			logger.Info("Unknown AI model '%s', using all available", aiModel)
		}
	}

	if !geminiAvailable && !grokAvailable && !cerebrasAvailable {
		logger.Info("No AI analyzers available - skipping AI analysis")
		return
	}

	// Collect ALL files to analyze - no limitations
	var analyzedFiles []string
	report.mutex.Lock()

	// Get max AI files from config
	maxAIFiles := report.Config.Linting.AIAnalysis.MaxFiles
	logger.Info("AI analysis config: max_files=%d, enabled=%t", maxAIFiles, report.Config.Linting.AIAnalysis.Enabled)

	if analyzeAllFiles {
		logger.Info("NOTE: Analyzing ALL files due to -ai-all flag")
	} else {
		logger.Info("Using config max_files setting: %d", maxAIFiles)
	}

	// Collect all files from all file types
	totalFiles := 0
	for fileType, fileList := range files {
		logger.Info("Processing %s files: %d files", fileType, len(fileList))
		analyzedFiles = append(analyzedFiles, fileList...)
		totalFiles += len(fileList)
	}

	// Apply limit only if not analyzing all files and limit is specified
	if !analyzeAllFiles && maxAIFiles > 0 && len(analyzedFiles) > maxAIFiles {
		logger.Info("Limiting AI analysis from %d to %d files", len(analyzedFiles), maxAIFiles)
		analyzedFiles = analyzedFiles[:maxAIFiles]
	} else {
		logger.Info("Will analyze ALL %d files with AI", len(analyzedFiles))
	}
	report.mutex.Unlock()

	if len(analyzedFiles) == 0 {
		logger.Info("No files to analyze with AI")
		return
	}

	logger.Info("Running AI analysis on %d files (one at a time)", len(analyzedFiles))

	// Process files sequentially, one at a time
	for i, file := range analyzedFiles {
		logger.Info("Processing file %d/%d: %s", i+1, len(analyzedFiles), file)
		analyzeFileWithAI(file, logger, geminiAvailable, grokAvailable, cerebrasAvailable, report)
	}

	logger.Info("AI analysis completed")
}

func analyzeFileWithAI(filename string, logger *logging.Logger, geminiAvailable, grokAvailable, cerebrasAvailable bool, report *LintReport) {
	logger.Info("Analyzing %s with AI", filename)

	// Load design principles and coding standards based on file type
	principles, err := loadDesignPrinciples(filename)
	if err != nil {
		logger.Error("Failed to load design principles: %v", err)
		return
	}

	// Read the file content
	fileContent, err := os.ReadFile(filename)
	if err != nil {
		logger.Error("Failed to read file %s: %v", filename, err)
		return
	}

	// Determine file type for context
	fileExt := strings.ToLower(filepath.Ext(filename))
	var fileType string
	switch fileExt {
	case ".go":
		fileType = "Go"
	case ".py":
		fileType = "Python"
	case ".sh", ".bash":
		fileType = "Shell/Bash"
	case ".js":
		fileType = "JavaScript"
	case ".ts":
		fileType = "TypeScript"
	default:
		fileType = "code"
	}

	prompt := fmt.Sprintf(`You are a senior software engineer performing a code review. Analyze this %s file for code quality, maintainability, and adherence to best practices.

FILE: %s

CODE:
%s

DESIGN PRINCIPLES AND STANDARDS:
%s

REVIEW TASK:
Analyze this code file and provide a concise, actionable review (2-3 paragraphs) covering:

1. **Code Quality Issues**: Identify specific problems with code structure, error handling, naming, or logic
2. **Maintainability Concerns**: Point out areas that could make future development difficult  
3. **Best Practice Violations**: Note any deviations from %s conventions or design principles
4. **Top 3 Actionable Fixes**: Provide specific, implementable recommendations

Focus on practical improvements that would make the code more robust, readable, and maintainable. Be specific about what should be changed and why.`, fileType, filename, string(fileContent), principles, fileType)

	var geminiAnalysis, grokAnalysis, cerebrasAnalysis string

	// Run Gemini analysis
	if geminiAvailable {
		if analysis := runAITool("./bin/gemini-analyzer", prompt, filename, logger, report); analysis != "" {
			geminiAnalysis = analysis
		}
	}

	// Run Grok analysis
	if grokAvailable {
		if analysis := runAITool("./bin/grok-analyzer", prompt, filename, logger, report); analysis != "" {
			grokAnalysis = analysis
		}
	}

	// Run Cerebras analysis
	if cerebrasAvailable {
		if analysis := runAITool("./bin/cerebras-analyzer", prompt, filename, logger, report); analysis != "" {
			cerebrasAnalysis = analysis
		}
	}

	// Log AI analysis results
	if geminiAnalysis != "" || grokAnalysis != "" || cerebrasAnalysis != "" {
		logger.Info("=== AI ANALYSIS FOR %s ===", filename)
		if geminiAnalysis != "" {
			logger.Info("Gemini Analysis: %s", geminiAnalysis)
		}
		if grokAnalysis != "" {
			logger.Info("Grok Analysis: %s", grokAnalysis)
		}
		if cerebrasAnalysis != "" {
			logger.Info("Cerebras Analysis: %s", cerebrasAnalysis)
		}
	} else {
		logger.Info("No AI analysis generated for %s", filename)
	}
}

func runAITool(tool, prompt, filename string, logger *logging.Logger, report *LintReport) string {
	// Get timeout from config or use default
	timeout := 30 * time.Second
	if report != nil && report.Config.Linting.AIAnalysis.TimeoutSeconds > 0 {
		timeout = time.Duration(report.Config.Linting.AIAnalysis.TimeoutSeconds) * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, tool, prompt, filename)
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			logger.Error("AI tool %s timed out after 30 seconds for file %s", tool, filename)
		} else {
			logger.Error("AI tool %s failed: %v", tool, err)
		}
		return ""
	}

	return strings.TrimSpace(string(output))
}

func loadDesignPrinciples(filename string) (string, error) {
	var principles strings.Builder

	// Always include general design principles
	if generalPrinciples, err := os.ReadFile("docs/DESIGN_PRINCIPLES_GUIDE.md"); err == nil {
		principles.WriteString("GENERAL DESIGN PRINCIPLES:\n")
		principles.Write(generalPrinciples)
		principles.WriteString("\n\n")
	}

	// Add language-specific coding standards based on file extension
	ext := strings.ToLower(filepath.Ext(filename))

	var codingStandardFile string
	switch ext {
	case ".go":
		codingStandardFile = "docs/GO_CODING_STANDARD.md"
	case ".py":
		codingStandardFile = "docs/PYTHON_CODING_STANDARD.md"
	case ".sh", ".bash":
		codingStandardFile = "docs/BASH_CODING_STANDARD.md"
	}

	if codingStandardFile != "" {
		if langStandards, err := os.ReadFile(codingStandardFile); err == nil {
			principles.WriteString("LANGUAGE-SPECIFIC CODING STANDARDS:\n")
			principles.Write(langStandards)
		}
	}

	result := principles.String()
	if result == "" {
		return "", fmt.Errorf("no design principles found")
	}

	return result, nil
}

func generateFinalReport(report *LintReport) {
	duration := report.EndTime.Sub(report.StartTime).Round(time.Second)
	report.log("=== COMPREHENSIVE LINT SUMMARY ===")
	report.log("Analyzed %d files in %s", report.FilesAnalyzed, duration)

	securityCount := countIssuesByCategory(report.Issues, Security)
	styleCount := countIssuesByCategory(report.Issues, Style)
	perfCount := countIssuesByCategory(report.Issues, Performance)
	usageCount := countIssuesByCategory(report.Issues, Usage)

	report.log("Found %d issues (%d security, %d style, %d performance, %d usage)",
		len(report.Issues), securityCount, styleCount, perfCount, usageCount)

	if len(report.Issues) > 0 {
		report.log("=== DETAILED ISSUES ===")

		// Sort issues by category and file
		sort.Slice(report.Issues, func(i, j int) bool {
			if report.Issues[i].Category != report.Issues[j].Category {
				return report.Issues[i].Category < report.Issues[j].Category
			}
			return report.Issues[i].File < report.Issues[j].File
		})

		// Group issues by category for better readability
		issuesByCategory := make(map[LintCategory][]Issue)
		for _, issue := range report.Issues {
			issuesByCategory[issue.Category] = append(issuesByCategory[issue.Category], issue)
		}

		for category := Security; category <= Usage; category++ {
			if issues, exists := issuesByCategory[category]; exists && len(issues) > 0 {
				report.log("--- %s ISSUES (%d) ---", strings.ToUpper(category.String()), len(issues))

				for _, issue := range issues {
					location := issue.File
					if issue.Line > 0 {
						location = fmt.Sprintf("%s:%d", issue.File, issue.Line)
					}

					report.log("[%s] %s – %s (tool: %s)",
						strings.ToUpper(issue.Severity), location, issue.Description, issue.Tool)

					if issue.AIAnalysis != "" {
						report.log("  AI Analysis: %s", issue.AIAnalysis)
					}
				}
				report.log("")
			}
		}

		// Summary by tool
		toolCounts := make(map[string]int)
		for _, issue := range report.Issues {
			toolCounts[issue.Tool]++
		}

		report.log("=== ISSUES BY TOOL ===")
		for tool, count := range toolCounts {
			report.log("%s: %d issues", tool, count)
		}
	} else {
		report.log("✅ No issues detected – excellent codebase!")
	}

	// Save JSON report
	jsonReport, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		report.log("Error marshaling JSON report: %v", err)
		return
	}
	jsonFile := strings.Replace(report.LogFile, ".log", ".json", 1)
	if err := os.WriteFile(jsonFile, jsonReport, 0600); err != nil {
		report.log("Error writing JSON report: %v", err)
		return
	}
	report.log("JSON report saved: %s", jsonFile)
}

func countIssuesByCategory(issues []Issue, category LintCategory) int {
	count := 0
	for _, issue := range issues {
		if issue.Category == category {
			count++
		}
	}
	return count
}

// Tool runner implementations (simplified versions focusing on core functionality)

func runGosec(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	// Use the specific files passed to the function instead of hardcoded ./...
	if len(files) == 0 {
		return "No Go files to analyze"
	}

	// Build command with specific files
	args := []string{"-quiet"}
	args = append(args, files...)

	cmd := exec.CommandContext(ctx, "gosec", args...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running gosec: %v\nOutput: %s", err, string(output))
	}

	// Parse the output and add issues to report
	parseGosecOutput(string(output), report)

	return string(output)
}

func runBandit(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No Python files to analyze"
	}
	// Use specific files instead of hardcoded -r .
	args := []string{}
	args = append(args, files...)
	cmd := exec.CommandContext(ctx, "bandit", args...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running bandit: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runGitleaks(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	// For gitleaks, we need to specify the source directory, but we can limit it
	// to the directory containing the files we want to analyze
	if len(files) == 0 {
		return "No files to analyze"
	}

	// Get the common directory for all files
	commonDir := getCommonDirectory(files)

	cmd := exec.CommandContext(ctx, "gitleaks", "detect", "--source", commonDir, "--no-git", "--report-format", "json")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running gitleaks: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runGitSecrets(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No files to analyze"
	}

	// Get the common directory for all files
	commonDir := getCommonDirectory(files)

	cmd := exec.CommandContext(ctx, "git-secrets", "--scan", commonDir)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running git-secrets: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runSafety(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	// Use safety with correct syntax
	cmd := exec.CommandContext(ctx, "safety", "check")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running safety: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runSemgrep(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No files to analyze"
	}

	// Use specific files instead of hardcoded .
	args := []string{"--config=auto"}
	args = append(args, files...)

	cmd := exec.CommandContext(ctx, "semgrep", args...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running semgrep: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runTrufflehog(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No files to analyze"
	}

	// Get the common directory for all files
	commonDir := getCommonDirectory(files)

	cmd := exec.CommandContext(ctx, "trufflehog", "filesystem", "--directory", commonDir, "--json")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running trufflehog: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

// getCommonDirectory returns the common directory for a list of files
func getCommonDirectory(files []string) string {
	if len(files) == 0 {
		return "."
	}

	// Start with the directory of the first file
	commonDir := filepath.Dir(files[0])

	// Find the common prefix directory
	for _, file := range files[1:] {
		dir := filepath.Dir(file)
		commonDir = findCommonPrefix(commonDir, dir)
	}

	return commonDir
}

// findCommonPrefix finds the common prefix between two paths
func findCommonPrefix(path1, path2 string) string {
	parts1 := strings.Split(filepath.Clean(path1), string(filepath.Separator))
	parts2 := strings.Split(filepath.Clean(path2), string(filepath.Separator))

	var common []string
	for i := 0; i < len(parts1) && i < len(parts2); i++ {
		if parts1[i] == parts2[i] {
			common = append(common, parts1[i])
		} else {
			break
		}
	}

	if len(common) == 0 {
		return "."
	}

	return filepath.Join(common...)
}

func runGofmt(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "gofmt", append([]string{"-l"}, files...)...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running gofmt: %v\nOutput: %s", err, string(output))
	}

	// Parse the output and add issues to report
	parseGofmtOutput(string(output), report)

	return string(output)
}

func runGolangciLint(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	// Use the specific files passed to the function instead of hardcoded ./...
	if len(files) == 0 {
		return "No Go files to analyze"
	}

	// Build command with specific files
	args := []string{"run", "--fix"}
	args = append(args, files...)

	cmd := exec.CommandContext(ctx, "golangci-lint", args...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running golangci-lint: %v\nOutput: %s", err, string(output))
	}

	// Parse the output and add issues to report
	parseGolangciLintOutput(string(output), report)

	return string(output)
}

func runStaticcheck(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	// Use the specific files passed to the function instead of hardcoded ./...
	if len(files) == 0 {
		return "No Go files to analyze"
	}

	// Build command with specific files
	args := []string{}
	args = append(args, files...)

	cmd := exec.CommandContext(ctx, "staticcheck", args...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running staticcheck: %v\nOutput: %s", err, string(output))
	}

	// Parse the output and add issues to report
	parseStaticcheckOutput(string(output), report)

	return string(output)
}

func runRuff(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No Python files to analyze"
	}
	cmd := exec.CommandContext(ctx, "ruff", "check", "--output-format=text")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running ruff: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runShellcheck(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "shellcheck", files...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running shellcheck: %v\nOutput: %s", err, string(output))
	}

	// Parse the output and add issues to report
	parseShellcheckOutput(string(output), report)

	return string(output)
}

func runFdupes(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "fdupes", "-r", ".")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running fdupes: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

// Parser functions for extracting issues from tool output

func parseGosecOutput(output string, report *LintReport) {
	lines := strings.Split(output, "\n")
	issuesFound := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Summary:") || strings.HasPrefix(line, "Gosec") {
			continue
		}

		// Parse gosec output format: [file:line] - Rule (Confidence: X, Severity: Y)
		if strings.Contains(line, "] - ") && strings.Contains(line, " (Confidence:") {
			parts := strings.Split(line, "] - ")
			if len(parts) == 2 {
				location := strings.TrimPrefix(parts[0], "[")
				rest := parts[1]

				// Extract rule name
				ruleParts := strings.Split(rest, " (Confidence:")
				if len(ruleParts) == 2 {
					rule := strings.TrimSpace(ruleParts[0])

					// Extract severity
					severity := "MEDIUM"
					if strings.Contains(rest, "Severity: HIGH") {
						severity = "HIGH"
					} else if strings.Contains(rest, "Severity: LOW") {
						severity = "LOW"
					}

					// Parse file and line
					fileLine := strings.Split(location, ":")
					file := fileLine[0]
					line := 0
					if len(fileLine) > 1 {
						if l, err := strconv.Atoi(fileLine[1]); err == nil {
							line = l
						}
					}

					report.AddIssue(Issue{
						Category:    Security,
						Severity:    severity,
						File:        file,
						Line:        line,
						Description: rule,
						Tool:        "gosec",
					})
					issuesFound++
				}
			}
		}
	}
	if report.logger != nil {
		report.logger.Info("parseGosecOutput: Found %d issues", issuesFound)
	}
}

func parseStaticcheckOutput(output string, report *LintReport) {
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// Parse staticcheck output format: file:line:col: message (code)
		if strings.Contains(line, ":") && strings.Contains(line, " (") {
			parts := strings.Split(line, ": ")
			if len(parts) >= 2 {
				location := parts[0]
				message := strings.TrimSuffix(parts[1], ")")
				if idx := strings.LastIndex(message, " ("); idx != -1 {
					message = message[:idx]
				}

				// Parse file and line
				fileLine := strings.Split(location, ":")
				file := fileLine[0]
				line := 0
				if len(fileLine) > 1 {
					if l, err := strconv.Atoi(fileLine[1]); err == nil {
						line = l
					}
				}

				report.AddIssue(Issue{
					Category:    Style,
					Severity:    "MEDIUM",
					File:        file,
					Line:        line,
					Description: message,
					Tool:        "staticcheck",
				})
			}
		}
	}
}

func parseGolangciLintOutput(output string, report *LintReport) {
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "level=") {
			continue
		}

		// Parse golangci-lint output format: file:line:col: message (linter)
		if strings.Contains(line, ":") && strings.Contains(line, " (") {
			parts := strings.Split(line, ": ")
			if len(parts) >= 2 {
				location := parts[0]
				message := strings.TrimSuffix(parts[1], ")")
				if idx := strings.LastIndex(message, " ("); idx != -1 {
					message = message[:idx]
				}

				// Parse file and line
				fileLine := strings.Split(location, ":")
				file := fileLine[0]
				line := 0
				if len(fileLine) > 1 {
					if l, err := strconv.Atoi(fileLine[1]); err == nil {
						line = l
					}
				}

				report.AddIssue(Issue{
					Category:    Style,
					Severity:    "MEDIUM",
					File:        file,
					Line:        line,
					Description: message,
					Tool:        "golangci-lint",
				})
			}
		}
	}
}

func parseGofmtOutput(output string, report *LintReport) {
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// gofmt -l outputs just file names that need formatting
		if strings.HasSuffix(line, ".go") {
			report.AddIssue(Issue{
				Category:    Style,
				Severity:    "LOW",
				File:        line,
				Description: "File needs gofmt formatting",
				Tool:        "gofmt",
			})
		}
	}
}

func parseShellcheckOutput(output string, report *LintReport) {
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// Parse shellcheck output format: file:line:col: message (code)
		if strings.Contains(line, ":") && strings.Contains(line, " (") {
			parts := strings.Split(line, ": ")
			if len(parts) >= 2 {
				location := parts[0]
				message := strings.TrimSuffix(parts[1], ")")
				if idx := strings.LastIndex(message, " ("); idx != -1 {
					message = message[:idx]
				}

				// Parse file and line
				fileLine := strings.Split(location, ":")
				file := fileLine[0]
				line := 0
				if len(fileLine) > 1 {
					if l, err := strconv.Atoi(fileLine[1]); err == nil {
						line = l
					}
				}

				report.AddIssue(Issue{
					Category:    Style,
					Severity:    "MEDIUM",
					File:        file,
					Line:        line,
					Description: message,
					Tool:        "shellcheck",
				})
			}
		}
	}
}

// Additional tool runner implementations

func runGolint(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "golint", "./...")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running golint: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runGoVet(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "go", "vet", "./...")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running go vet: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runBlack(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No Python files to analyze"
	}
	cmd := exec.CommandContext(ctx, "black", "--check", "--diff", ".")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running black: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runFlake8(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No Python files to analyze"
	}
	// Use comprehensive flake8 with correct syntax
	args := append([]string{"--max-line-length=100", "--statistics", "--count"}, files...)
	cmd := exec.CommandContext(ctx, "flake8", args...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running flake8: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runPycodestyle(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No Python files to analyze"
	}
	cmd := exec.CommandContext(ctx, "pycodestyle", "--statistics", ".")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running pycodestyle: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runPylint(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No Python files to analyze"
	}
	// Use comprehensive checks with correct pylint syntax
	args := append([]string{"--reports=y", "--output-format=text", "--score=y"}, files...)
	cmd := exec.CommandContext(ctx, "pylint", args...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running pylint: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runWemakePythonStyleguide(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	if len(files) == 0 {
		return "No Python files to analyze"
	}
	cmd := exec.CommandContext(ctx, "wemake-python-styleguide", files...)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running wemake-python-styleguide: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runYala(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "yala", ".")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running yala: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runShfmt(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "shfmt", "-d", ".")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running shfmt: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runCommitlint(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	// Check the last commit message
	cmd := exec.CommandContext(ctx, "git", "log", "-1", "--pretty=%B")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf("Error getting commit message: %v", err)
	}
	commitMsg := strings.TrimSpace(string(output))

	if commitMsg == "" {
		return "No commit message found"
	}

	// Use commitlint to check the message
	cmd = exec.CommandContext(ctx, "commitlint", "--from", "HEAD~1", "--to", "HEAD", "--verbose")
	output, err = cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running commitlint: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

func runMegaLinter(ctx context.Context, files []string, report *LintReport, logger *logging.Logger) string {
	cmd := exec.CommandContext(ctx, "mega-linter-runner", "--flavor", "python", "--release", "v6")
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		return fmt.Sprintf("Error running mega-linter: %v\nOutput: %s", err, string(output))
	}
	return string(output)
}

// Parser functions for new tools

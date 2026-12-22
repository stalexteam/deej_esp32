package deej

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/stalexteam/deej_esp32/pkg/deej/util"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	buildTypeRelease = "release"

	logDirectory = "logs"
	logFilename  = "deej-latest-run.log"

	// the log file is rotated when it reaches this size, keeping this many old ones
	logMaxSizeMB  = 20
	logMaxBackups = 3

	// output of the Go runtime when the process crashes
	crashLogFilename  = "deej-crash.log"
	crashLogMaxSizeMB = 5
)

// newLogFile creates a log file that's rotated when it gets too big
func newLogFile(path string) (*lumberjack.Logger, error) {

	// delete a log file left by a version that didn't limit its size. those can take up gigabytes, and rotating
	// such a file would only rename it, keeping it around until enough new logs are written
	if info, err := os.Stat(path); err == nil && info.Size() > logMaxSizeMB*1024*1024 {
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove oversized log file: %w", err)
		}
	}

	return &lumberjack.Logger{
		Filename:   path,
		MaxSize:    logMaxSizeMB,
		MaxBackups: logMaxBackups,
	}, nil
}

// SetupCrashLog makes unrecovered panics and fatal runtime errors get written to a file.
// by default these are only printed to stderr, which doesn't exist in release builds - so deej would just vanish
func SetupCrashLog(buildType string, version string) error {
	if buildType != buildTypeRelease {
		return nil
	}

	path := filepath.Join(logDirectory, crashLogFilename)

	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if info, err := os.Stat(path); err == nil && info.Size() > crashLogMaxSizeMB*1024*1024 {
		flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}

	file, err := os.OpenFile(path, flags, 0644)
	if err != nil {
		return fmt.Errorf("open crash log: %w", err)
	}
	defer file.Close() // the runtime duplicates the handle

	if _, err := fmt.Fprintf(file, "--- %s started, version %s\n", time.Now().Format("2006-01-02 15:04:05"), version); err != nil {
		return fmt.Errorf("write crash log: %w", err)
	}

	if err := debug.SetCrashOutput(file, debug.CrashOptions{}); err != nil {
		return fmt.Errorf("set crash output: %w", err)
	}

	return nil
}

// NewLogger provides a logger instance for the whole program
func NewLogger(buildType string) (*zap.SugaredLogger, error) {
	var loggerConfig zap.Config

	// release: info and above, log to file only (no UI)
	if buildType == buildTypeRelease {
		if err := util.EnsureDirExists(logDirectory); err != nil {
			return nil, fmt.Errorf("ensure log directory exists: %w", err)
		}

		loggerConfig = zap.NewProductionConfig()

		loggerConfig.Encoding = "console"

		// development: debug and above, log to stderr only, colorful
	} else {
		loggerConfig = zap.NewDevelopmentConfig()

		// make it colorful
		loggerConfig.EncoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
	}

	// all build types: make it readable
	loggerConfig.EncoderConfig.EncodeCaller = nil
	loggerConfig.EncoderConfig.EncodeTime = func(t time.Time, enc zapcore.PrimitiveArrayEncoder) {
		enc.AppendString(t.Format("2006-01-02 15:04:05.000"))
	}

	loggerConfig.EncoderConfig.EncodeName = func(s string, enc zapcore.PrimitiveArrayEncoder) {
		enc.AppendString(fmt.Sprintf("%-27s", s))
	}

	// disable stack traces for cleaner logs
	loggerConfig.DisableStacktrace = true

	options := []zap.Option{}

	// zap can't limit the size of its output file, so replace it with one that's rotated
	if buildType == buildTypeRelease {
		output, err := newLogFile(filepath.Join(logDirectory, logFilename))
		if err != nil {
			return nil, err
		}

		options = append(options, zap.WrapCore(func(zapcore.Core) zapcore.Core {
			return zapcore.NewCore(
				zapcore.NewConsoleEncoder(loggerConfig.EncoderConfig),
				zapcore.AddSync(output),
				loggerConfig.Level)
		}))
	}

	logger, err := loggerConfig.Build(options...)
	if err != nil {
		return nil, fmt.Errorf("create zap logger: %w", err)
	}

	// no reason not to use the sugared logger - it's fast enough for anything we're gonna do
	sugar := logger.Sugar()

	return sugar, nil
}

package cmd

import (
	"fmt"
	"path/filepath"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/server"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	"github.com/spf13/cast"
	"github.com/spf13/cobra"
	"github.com/syndtr/goleveldb/leveldb/filter"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const (
	flagApplicationDBWriteBufferMB = "application-db.write-buffer-mb"

	// goleveldb keeps up to two write buffers in memory, so this bounds the
	// extra memory of one node to 512 MiB.
	maxApplicationDBWriteBufferMB = 256
)

// applicationDBConfig holds node-local tuning of application.db. It never
// affects committed state.
type applicationDBConfig struct {
	// WriteBufferMB is the goleveldb write buffer in MiB; 0 keeps the default.
	WriteBufferMB int `mapstructure:"write-buffer-mb"`
}

func defaultApplicationDBConfig() applicationDBConfig {
	return applicationDBConfig{}
}

func readApplicationDBConfig(appOpts servertypes.AppOptions) (applicationDBConfig, error) {
	cfg := defaultApplicationDBConfig()
	raw := appOpts.Get(flagApplicationDBWriteBufferMB)
	if raw == nil {
		// An app.toml written before this section existed.
		return cfg, nil
	}
	size, err := cast.ToIntE(raw)
	if err != nil {
		return cfg, fmt.Errorf("%s: %w", flagApplicationDBWriteBufferMB, err)
	}
	if size < 0 || size > maxApplicationDBWriteBufferMB {
		return cfg, fmt.Errorf("%s must be between 0 and %d, got %d", flagApplicationDBWriteBufferMB, maxApplicationDBWriteBufferMB, size)
	}
	cfg.WriteBufferMB = size
	return cfg, nil
}

// addStartFlags adds the start flags and reads the application.db section
// before the start command opens the database: the opener receives only the
// home directory and the backend.
func (f *startAppFactory) addStartFlags(startCmd *cobra.Command) {
	addModuleInitFlags(startCmd)
	startCmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		cfg, err := readApplicationDBConfig(server.GetServerContextFromCmd(cmd).Viper)
		if err != nil {
			return err
		}
		f.applicationDB = cfg
		return nil
	}
}

func (f *startAppFactory) openDB(rootDir string, backend dbm.BackendType) (dbm.DB, error) {
	return openApplicationDB(rootDir, backend, f.applicationDB)
}

func openApplicationDB(rootDir string, backend dbm.BackendType, cfg applicationDBConfig) (dbm.DB, error) {
	dataDir := filepath.Join(rootDir, "data")
	if cfg.WriteBufferMB == 0 {
		return dbm.NewDB("application", backend, dataDir)
	}
	if backend != dbm.GoLevelDBBackend {
		return nil, fmt.Errorf("%s requires the %s backend, got %s", flagApplicationDBWriteBufferMB, dbm.GoLevelDBBackend, backend)
	}
	return dbm.NewGoLevelDBWithOpts("application", dataDir, &opt.Options{
		Filter:      filter.NewBloomFilter(10), // as cosmos-db opens it
		WriteBuffer: cfg.WriteBufferMB * opt.MiB,
	})
}

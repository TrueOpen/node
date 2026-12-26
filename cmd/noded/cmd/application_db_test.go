package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/server"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestInitAppConfigKeepsDefaultApplicationDBWriteBuffer(t *testing.T) {
	templateText, rawConfig := initAppConfig()
	require.Contains(t, templateText, "[application-db]")
	require.Contains(t, templateText, "write-buffer-mb = {{ .ApplicationDB.WriteBufferMB }}")
	cfg, ok := rawConfig.(appConfig)
	require.True(t, ok)
	require.Zero(t, cfg.ApplicationDB.WriteBufferMB)
}

func TestReadApplicationDBConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  any
		want int
		fail bool
	}{
		{name: "section missing"},
		{name: "zero keeps the default", raw: 0},
		{name: "set", raw: int64(32), want: 32},
		{name: "set from the environment", raw: "64", want: 64},
		{name: "largest", raw: maxApplicationDBWriteBufferMB, want: maxApplicationDBWriteBufferMB},
		{name: "negative", raw: -1, fail: true},
		{name: "too large", raw: maxApplicationDBWriteBufferMB + 1, fail: true},
		{name: "not a number", raw: "32MB", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := viper.New()
			if tc.raw != nil {
				v.Set(flagApplicationDBWriteBufferMB, tc.raw)
			}
			cfg, err := readApplicationDBConfig(v)
			if tc.fail {
				require.ErrorContains(t, err, flagApplicationDBWriteBufferMB)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.WriteBufferMB)
		})
	}
}

func TestStartCommandPassesWriteBufferToTheOpener(t *testing.T) {
	factory := &startAppFactory{}
	var opened applicationDBConfig
	startCmd := server.StartCmdWithOptions(factory.newApp, t.TempDir(), server.StartCmdOptions{AddFlags: factory.addStartFlags})
	startCmd.RunE = func(*cobra.Command, []string) error {
		opened = factory.applicationDB
		return nil
	}
	serverCtx := server.NewDefaultContext()
	serverCtx.Viper.Set(flagApplicationDBWriteBufferMB, 32)
	startCmd.SetContext(context.WithValue(t.Context(), server.ServerContextKey, serverCtx))
	startCmd.SetArgs([]string{})
	require.NoError(t, startCmd.Execute())
	require.Equal(t, 32, opened.WriteBufferMB)

	serverCtx.Viper.Set(flagApplicationDBWriteBufferMB, -1)
	require.ErrorContains(t, startCmd.Execute(), flagApplicationDBWriteBufferMB)
}

// A database must stay readable when the setting is changed in either
// direction, and data below the write buffer size must survive a reopen.
func TestOpenApplicationDBAcrossWriteBufferSizes(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	for i, size := range []int{0, 32, 64, 0} {
		db, err := openApplicationDB(home, dbm.GoLevelDBBackend, applicationDBConfig{WriteBufferMB: size})
		require.NoError(t, err)
		for j := 0; j < i; j++ {
			got, err := db.Get([]byte{byte(j)})
			require.NoError(t, err)
			require.Equal(t, []byte{byte(j), 1}, got)
		}
		require.NoError(t, db.SetSync([]byte{byte(i)}, []byte{byte(i), 1}))
		require.NoError(t, db.Close())
	}
}

func TestOpenApplicationDBRejectsWriteBufferOnOtherBackends(t *testing.T) {
	_, err := openApplicationDB(t.TempDir(), dbm.MemDBBackend, applicationDBConfig{WriteBufferMB: 32})
	require.ErrorContains(t, err, "goleveldb")
	db, err := openApplicationDB(t.TempDir(), dbm.MemDBBackend, applicationDBConfig{})
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

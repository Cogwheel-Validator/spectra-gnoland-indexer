package mainoperator

import (
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/config"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/integrity"
	mainTypes "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/main_types"
)

// IntegrityTools holds the check and recover operators, built from the same
// constructors (config, database, RPC, caches, data processor) as the run modes.
type IntegrityTools struct {
	ChainName string
	Checker   *integrity.Checker
	mc        *MajorConstructors
}

// InitIntegrity loads the config and environment and connects to the database and
// the RPC. Like InitMainOperator it exits the program on any setup failure.
func InitIntegrity(
	configPath string,
	envPath string,
	rpcFlags mainTypes.RpcFlags,
	skipMigrationCheck bool,
) *IntegrityTools {
	conf, err := config.LoadConfig(configPath)
	if err != nil {
		l.Fatal("failed to load config", "error", err)
	}
	env, err := config.LoadEnvironment(envPath)
	if err != nil {
		l.Fatal("failed to load environment", "error", err)
	}

	mc := initializeMajorConstructors(conf, env, conf.ChainName, rpcFlags, skipMigrationCheck)
	return &IntegrityTools{
		ChainName: conf.ChainName,
		Checker:   integrity.NewChecker(mc.db, mc.queryOperator, conf.ChainName),
		mc:        mc,
	}
}

// Recoverer returns a recoverer that writes through the indexer's data processor.
func (t *IntegrityTools) Recoverer(opts integrity.RecoverOptions) *integrity.Recoverer {
	return integrity.NewRecoverer(t.mc.db, t.mc.queryOperator, t.mc.dataProcessor, t.ChainName, opts)
}

// Close closes the database pool and the RPC client.
func (t *IntegrityTools) Close() {
	if err := t.mc.cleanup(); err != nil {
		l.Error("cleanup failed", "error", err)
	}
}

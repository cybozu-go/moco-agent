package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	mocoagent "github.com/cybozu-go/moco-agent"
	"github.com/go-logr/logr"
	"github.com/jmoiron/sqlx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeSQLExecer simulates the plugin-related statements of mysqld in memory.
// pluginStatus maps a plugin name to its PLUGIN_STATUS; absence means the
// plugin is not registered. installErr, when set, makes INSTALL PLUGIN fail.
// uninstallKeepsLoaded, when set, makes UNINSTALL PLUGIN leave the plugin
// DELETED but loaded, as mysqld does while the plugin is referenced.
// statusErrAfterUninstall, when set, fails the status query of a plugin that
// has been uninstalled, simulating a query failure right after UNINSTALL.
type fakeSQLExecer struct {
	pluginStatus            map[string]string
	enabledCount            int
	installErr              error
	uninstallKeepsLoaded    bool
	statusErrAfterUninstall error
	uninstalled             map[string]bool
}

func (f *fakeSQLExecer) ExecContext(_ context.Context, query string, _ ...any) (sql.Result, error) {
	switch {
	case strings.HasPrefix(query, "INSTALL PLUGIN"):
		if f.installErr != nil {
			return nil, f.installErr
		}
		f.pluginStatus[strings.Fields(query)[2]] = pluginStatusActive
		return nil, nil
	case strings.HasPrefix(query, "UNINSTALL PLUGIN"):
		name := strings.Fields(query)[2]
		if f.uninstallKeepsLoaded {
			f.pluginStatus[name] = "DELETED"
		} else {
			delete(f.pluginStatus, name)
		}
		if f.uninstalled == nil {
			f.uninstalled = map[string]bool{}
		}
		f.uninstalled[name] = true
		return nil, nil
	case strings.HasPrefix(query, "SET GLOBAL"):
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected exec: %s", query)
}

func (f *fakeSQLExecer) GetContext(_ context.Context, dest any, query string, args ...any) error {
	switch {
	case strings.Contains(query, "information_schema.plugins"):
		name := args[0].(string)
		if f.statusErrAfterUninstall != nil && f.uninstalled[name] {
			return f.statusErrAfterUninstall
		}
		status, ok := f.pluginStatus[name]
		if !ok {
			return sql.ErrNoRows
		}
		*(dest.(*string)) = status
		return nil
	case strings.Contains(query, "performance_schema.global_variables"):
		*(dest.(*int)) = f.enabledCount
		return nil
	case strings.Contains(query, "replication_optimize_for_static_plugin_config"),
		strings.Contains(query, "super_read_only"):
		*(dest.(*bool)) = false
		return nil
	}
	return fmt.Errorf("unexpected get: %s", query)
}

var _ = Describe("MigrateSemiSyncPlugins with a fake executor", func() {
	Context("when INSTALL PLUGIN fails", func() {
		It("should report an incomplete migration when the install fails after its legacy uninstall", func() {
			f := &fakeSQLExecer{
				pluginStatus: map[string]string{
					"rpl_semi_sync_master": pluginStatusActive,
					"rpl_semi_sync_slave":  pluginStatusActive,
				},
				installErr: errors.New("injected install failure"),
			}

			err := MigrateSemiSyncPlugins(context.Background(), f)
			Expect(err).To(MatchError(ErrSemiSyncMigrationIncomplete))

			By("verifying the failing pair's legacy plugin was uninstalled")
			Expect(f.pluginStatus).NotTo(HaveKey("rpl_semi_sync_master"))

			By("verifying the remaining pair was left untouched")
			Expect(f.pluginStatus).To(HaveKeyWithValue("rpl_semi_sync_slave", pluginStatusActive))
		})
	})

	Context("when the status query fails right after a successful UNINSTALL", func() {
		It("should report an incomplete migration without installing the replacement", func() {
			f := &fakeSQLExecer{
				pluginStatus: map[string]string{
					"rpl_semi_sync_master": pluginStatusActive,
					"rpl_semi_sync_slave":  pluginStatusActive,
				},
				statusErrAfterUninstall: errors.New("injected status query failure"),
			}

			err := MigrateSemiSyncPlugins(context.Background(), f)
			Expect(err).To(MatchError(ErrSemiSyncMigrationIncomplete))

			By("verifying the legacy plugin of the failing pair was uninstalled")
			Expect(f.pluginStatus).NotTo(HaveKey("rpl_semi_sync_master"))

			By("verifying the replacement was not installed")
			Expect(f.pluginStatus).NotTo(HaveKey("rpl_semi_sync_source"))
		})
	})

	Context("when a legacy plugin is still loaded after UNINSTALL", func() {
		It("should abort the pair before installing the replacement", func() {
			f := &fakeSQLExecer{
				pluginStatus: map[string]string{
					"rpl_semi_sync_master": pluginStatusActive,
					"rpl_semi_sync_slave":  pluginStatusActive,
				},
				uninstallKeepsLoaded: true,
			}

			err := MigrateSemiSyncPlugins(context.Background(), f)
			Expect(err).To(MatchError(ContainSubstring("still loaded after UNINSTALL")))

			By("verifying the error does not request a crash while the legacy plugin still runs")
			Expect(err).NotTo(MatchError(ErrSemiSyncMigrationIncomplete))

			By("verifying the replacement was not installed alongside the loaded legacy plugin")
			Expect(f.pluginStatus).NotTo(HaveKey("rpl_semi_sync_source"))
		})
	})
})

var _ = Describe("ensureMOCOPlugins", func() {
	It("should not wrap an install failure in the migration sentinel", func() {
		f := &fakeSQLExecer{
			pluginStatus: map[string]string{
				"rpl_semi_sync_source":  pluginStatusActive,
				"rpl_semi_sync_replica": pluginStatusActive,
			},
			installErr: errors.New("injected install failure"),
		}

		err := ensureMOCOPlugins(context.Background(), f)
		Expect(err).To(HaveOccurred())
		Expect(err).NotTo(MatchError(ErrSemiSyncMigrationIncomplete))
	})

	It("should report a registered but not ACTIVE plugin without running INSTALL", func() {
		f := &fakeSQLExecer{
			pluginStatus: map[string]string{
				"rpl_semi_sync_source":  pluginStatusActive,
				"rpl_semi_sync_replica": pluginStatusActive,
				"clone":                 "DELETED",
			},
		}

		err := ensureMOCOPlugins(context.Background(), f)
		Expect(err).To(MatchError(ContainSubstring("manual intervention required")))

		By("verifying INSTALL was not run on the registered plugin")
		Expect(f.pluginStatus).To(HaveKeyWithValue("clone", "DELETED"))
	})
})

var _ = Describe("MigrateSemiSyncPlugins", func() {
	Context("on an instance with only the new plugins", func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeEach(func() {
			db, ctx = startPluginTestMySQLD(replicaHost, replicaPort, replicaServerID)
			Expect(globalBool(ctx, db, "super_read_only")).To(BeTrue())
		})

		It("should be a no-op", func() {
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_source")).To(Equal(pluginStatusActive))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(Equal(pluginStatusActive))
			Expect(globalBool(ctx, db, "super_read_only")).To(BeTrue())
		})
	})

	Context("after a migration interrupted between UNINSTALL and INSTALL", func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeEach(func() {
			db, ctx = startPluginTestMySQLD(replicaHost, replicaPort, replicaServerID)

			By("removing the new replica plugin with no legacy plugin left")
			Expect(execAll(ctx, db,
				`SET sql_log_bin=OFF`,
				`SET GLOBAL super_read_only=OFF`,
				`SET GLOBAL replication_optimize_for_static_plugin_config=OFF`,
				`UNINSTALL PLUGIN rpl_semi_sync_replica`,
				`SET GLOBAL replication_optimize_for_static_plugin_config=ON`,
				`SET GLOBAL super_read_only=ON`,
				`SET sql_log_bin=ON`,
			)).To(Succeed())
		})

		It("should install the missing new plugin", func() {
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(Equal(pluginStatusActive))
		})
	})

	Context("when a new plugin is registered but not ACTIVE", func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeEach(func() {
			db, ctx = startPluginTestMySQLD(replicaHost, replicaPort, replicaServerID)

			By("leaving the replica plugin DELETED by uninstalling it while replication_optimize_for_static_plugin_config is ON")
			Expect(execAll(ctx, db,
				`SET sql_log_bin=OFF`,
				`SET GLOBAL super_read_only=OFF`,
				`UNINSTALL PLUGIN rpl_semi_sync_replica`,
				`SET GLOBAL super_read_only=ON`,
				`SET sql_log_bin=ON`,
			)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(Equal("DELETED"))
		})

		It("should fail fast without touching anything", func() {
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(MatchError(ContainSubstring("manual intervention required")))

			By("verifying the DELETED plugin was left as is")
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(Equal("DELETED"))

			By("verifying super_read_only was restored to ON after the failure")
			Expect(globalBool(ctx, db, "super_read_only")).To(BeTrue())
		})
	})

	Context("on an instance with a legacy plugin left DELETED by an out-of-band uninstall", func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeEach(func() {
			db, ctx = startPluginTestMySQLD(replicaHost, replicaPort, replicaServerID)
			resetSemiSyncPlugins(ctx, db, true)

			By("leaving the legacy source plugin DELETED by uninstalling it while replication_optimize_for_static_plugin_config is ON")
			Expect(execAll(ctx, db,
				`SET sql_log_bin=OFF`,
				`SET GLOBAL super_read_only=OFF`,
				`UNINSTALL PLUGIN rpl_semi_sync_master`,
				`SET GLOBAL super_read_only=ON`,
				`SET sql_log_bin=ON`,
			)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(Equal("DELETED"))
		})

		It("should treat the plugin unloaded by disabling the optimization as uninstalled", func() {
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_source")).To(Equal(pluginStatusActive))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(Equal(pluginStatusActive))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(BeEmpty())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_slave")).To(BeEmpty())
		})
	})

	// Ordered only shares the mysqld through BeforeAll; every spec rebuilds
	// its own plugin state in BeforeEach and does not depend on spec order.
	Context("on an instance running the legacy plugins", Ordered, func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeAll(func() {
			db, ctx = startPluginTestMySQLD(replicaHost, replicaPort, replicaServerID)
		})

		BeforeEach(func() {
			By("downgrading to legacy semi-sync plugins to simulate an instance initialized before the rename")
			resetSemiSyncPlugins(ctx, db, true)
		})

		It("should skip the migration while source-side semi-sync is enabled", func() {
			setGlobal(ctx, db, `rpl_semi_sync_master_enabled=ON`)
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(Equal(pluginStatusActive))
		})

		It("should skip the migration while replica-side semi-sync is enabled", func() {
			setGlobal(ctx, db, `rpl_semi_sync_slave_enabled=ON`)
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_slave")).To(Equal(pluginStatusActive))
		})

		It("should defer the uninstall when semi-sync gets enabled after the pair-level check", func() {
			// Calling uninstallLegacySemiSyncPlugin directly exercises the
			// re-check inside the optimize guard, which replaceLegacySemiSyncPlugin's
			// check phase would otherwise short-circuit.
			setGlobal(ctx, db, `rpl_semi_sync_master_enabled=ON`)
			Expect(uninstallLegacySemiSyncPlugin(ctx, db, "rpl_semi_sync_master")).To(MatchError(errSemiSyncInUse))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(Equal(pluginStatusActive))
		})

		It("should get refused by mysqld when installing a new plugin alongside the loaded legacy one", func() {
			setGlobal(ctx, db, `super_read_only=OFF`)
			_, err := db.ExecContext(ctx, `INSTALL PLUGIN rpl_semi_sync_source SONAME 'semisync_source.so'`)
			Expect(err).To(MatchError(ContainSubstring("rpl_semi_sync_master")))
		})

		It("should repair a missing new plugin while the remaining legacy side is enabled", func() {
			By("simulating a migration interrupted after the legacy source plugin was uninstalled")
			Expect(execAll(ctx, db,
				`SET sql_log_bin=OFF`,
				`SET GLOBAL super_read_only=OFF`,
				`SET GLOBAL replication_optimize_for_static_plugin_config=OFF`,
				`UNINSTALL PLUGIN rpl_semi_sync_master`,
				`SET GLOBAL replication_optimize_for_static_plugin_config=ON`,
				`SET GLOBAL super_read_only=ON`,
				`SET sql_log_bin=ON`,
			)).To(Succeed())
			setGlobal(ctx, db, `rpl_semi_sync_slave_enabled=ON`)

			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())

			By("verifying the missing source plugin was installed")
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_source")).To(Equal(pluginStatusActive))

			By("verifying the enabled legacy replica side was left untouched")
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_slave")).To(Equal(pluginStatusActive))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(BeEmpty())
		})

		It("should replace the legacy plugins with the new ones", func() {
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())

			By("verifying the new plugins are ACTIVE")
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_source")).To(Equal(pluginStatusActive))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(Equal(pluginStatusActive))

			By("verifying the legacy plugin rows are gone")
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(BeEmpty())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_slave")).To(BeEmpty())

			By("verifying super_read_only was restored to ON")
			Expect(globalBool(ctx, db, "super_read_only")).To(BeTrue())

			By("verifying replication_optimize_for_static_plugin_config was restored to ON")
			Expect(globalBool(ctx, db, "replication_optimize_for_static_plugin_config")).To(BeTrue())

			By("verifying a second run is a no-op")
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
		})
	})
})

// Ordered only shares the mysqld and the agent through BeforeAll; every spec
// rebuilds its own plugin state in BeforeEach and does not depend on spec
// order.
var _ = Describe("GetMySQLGlobalVariable", Ordered, func() {
	var agent *Agent
	var db *sqlx.DB
	var ctx context.Context

	BeforeAll(func() {
		db, ctx = startPluginTestMySQLD(donorHost, donorPort, donorServerID)

		sockFile := filepath.Join(socketDir(donorHost), "mysqld.sock")
		conf := MySQLAccessorConfig{
			Host:              "localhost",
			Port:              donorPort,
			Password:          agentUserPassword,
			ConnMaxIdleTime:   30 * time.Minute,
			ConnectionTimeout: 3 * time.Second,
			ReadTimeout:       30 * time.Second,
		}
		var err error
		agent, err = New(conf, testClusterName, sockFile, "", maxDelayThreshold, time.Second, testLogger)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { agent.CloseDB() })
	})

	Context("with the source/replica plugins", func() {
		BeforeEach(func() {
			resetSemiSyncPlugins(ctx, db, false)
			setGlobal(ctx, db, `rpl_semi_sync_source_wait_for_replica_count=3`)
		})

		It("should read the wait count", func() {
			gv, err := agent.GetMySQLGlobalVariable(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(gv.RplSemiSyncWaitForReplicaCount).To(Equal(3))
		})
	})

	Context("with the legacy master/slave plugins", func() {
		BeforeEach(func() {
			resetSemiSyncPlugins(ctx, db, true)
			setGlobal(ctx, db, `rpl_semi_sync_master_wait_for_slave_count=2`)
		})

		It("should read the wait count", func() {
			gv, err := agent.GetMySQLGlobalVariable(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(gv.RplSemiSyncWaitForReplicaCount).To(Equal(2))
		})
	})

	Context("across the migration", func() {
		BeforeEach(func() {
			resetSemiSyncPlugins(ctx, db, true)
		})

		It("should follow the migration back to the source/replica plugins", func() {
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())

			gv, err := agent.GetMySQLGlobalVariable(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(gv.RplSemiSyncWaitForReplicaCount).To(Equal(1), "the new plugin starts with its default settings")

			setGlobal(ctx, db, `rpl_semi_sync_source_wait_for_replica_count=4`)
			gv, err = agent.GetMySQLGlobalVariable(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(gv.RplSemiSyncWaitForReplicaCount).To(Equal(4))
		})
	})
})

// semiSyncPluginDefs lists every semi-sync plugin either name set can leave
// registered, with the variable that must be disabled before UNINSTALL.
var semiSyncPluginDefs = []struct {
	name       string
	enabledVar string
}{
	{"rpl_semi_sync_source", "rpl_semi_sync_source_enabled"},
	{"rpl_semi_sync_replica", "rpl_semi_sync_replica_enabled"},
	{"rpl_semi_sync_master", "rpl_semi_sync_master_enabled"},
	{"rpl_semi_sync_slave", "rpl_semi_sync_slave_enabled"},
}

// resetSemiSyncPlugins rebuilds the semi-sync plugin state from scratch:
// every registered semi-sync plugin is disabled and uninstalled, and the
// requested name set is installed with its default settings. Specs build
// their own precondition with this helper instead of depending on the state
// a previous spec left behind.
func resetSemiSyncPlugins(ctx context.Context, db *sqlx.DB, legacy bool) {
	GinkgoHelper()

	stmts := []string{
		`SET sql_log_bin=OFF`,
		`SET GLOBAL super_read_only=OFF`,
		`SET GLOBAL replication_optimize_for_static_plugin_config=OFF`,
	}
	for _, p := range semiSyncPluginDefs {
		status := pluginStatus(ctx, db, p.name)
		// A DELETED plugin cannot be uninstalled nor reinstalled until the
		// mysqld restarts; a spec that leaves one behind must use its own
		// mysqld instead of relying on this reset.
		Expect(status).To(BeElementOf("", pluginStatusActive))
		if status == pluginStatusActive {
			stmts = append(stmts,
				"SET GLOBAL "+p.enabledVar+"=OFF",
				"UNINSTALL PLUGIN "+p.name)
		}
	}
	if legacy {
		stmts = append(stmts,
			`INSTALL PLUGIN rpl_semi_sync_master SONAME 'semisync_master.so'`,
			`INSTALL PLUGIN rpl_semi_sync_slave SONAME 'semisync_slave.so'`)
	} else {
		stmts = append(stmts,
			`INSTALL PLUGIN rpl_semi_sync_source SONAME 'semisync_source.so'`,
			`INSTALL PLUGIN rpl_semi_sync_replica SONAME 'semisync_replica.so'`)
	}
	stmts = append(stmts,
		`SET GLOBAL replication_optimize_for_static_plugin_config=ON`,
		`SET GLOBAL super_read_only=ON`,
		`SET sql_log_bin=ON`,
	)
	Expect(execAll(ctx, db, stmts...)).To(Succeed())
}

// startPluginTestMySQLD starts a mysqld container and returns an admin
// connection to it. Cleanup is registered with DeferCleanup, so it runs when
// the calling container (or spec, when called from BeforeEach) finishes.
func startPluginTestMySQLD(host string, port, serverID int) (*sqlx.DB, context.Context) {
	GinkgoHelper()

	StartMySQLD(host, port, serverID)
	DeferCleanup(func() { StopAndRemoveMySQLD(host) })

	sockFile := filepath.Join(socketDir(host), "mysqld.sock")
	db, err := GetMySQLConnLocalSocket(mocoagent.AdminUser, adminUserPassword, sockFile)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { db.Close() })

	return db, logr.NewContext(context.Background(), testLogger)
}

// pluginStatus returns the PLUGIN_STATUS of the plugin, or "" if it is not
// registered.
func pluginStatus(ctx context.Context, db *sqlx.DB, name string) string {
	GinkgoHelper()

	var status string
	err := db.GetContext(ctx, &status,
		`SELECT PLUGIN_STATUS FROM information_schema.plugins WHERE PLUGIN_NAME=?`, name)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	Expect(err).NotTo(HaveOccurred())
	return status
}

func globalBool(ctx context.Context, db *sqlx.DB, name string) bool {
	GinkgoHelper()

	var v bool
	Expect(db.GetContext(ctx, &v, "SELECT @@global."+name)).To(Succeed())
	return v
}

func setGlobal(ctx context.Context, db *sqlx.DB, assignment string) {
	GinkgoHelper()

	_, err := db.ExecContext(ctx, "SET GLOBAL "+assignment)
	Expect(err).NotTo(HaveOccurred())
}

// execAll runs each query through a single pinned *sqlx.Conn so that
// session-scoped settings (e.g. SET sql_log_bin=OFF) reliably apply to
// the subsequent statements. Without pinning, *sqlx.DB may hop across
// pooled connections and silently lose those settings.
func execAll(ctx context.Context, db *sqlx.DB, queries ...string) error {
	conn, err := db.Connx(ctx)
	if err != nil {
		return fmt.Errorf("failed to acquire connection: %w", err)
	}
	defer conn.Close()
	for _, q := range queries {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("failed to run %q: %w", q, err)
		}
	}
	return nil
}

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
type fakeSQLExecer struct {
	pluginStatus         map[string]string
	enabledCount         int
	installErr           error
	uninstallKeepsLoaded bool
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
		return nil, nil
	case strings.HasPrefix(query, "SET GLOBAL"):
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected exec: %s", query)
}

func (f *fakeSQLExecer) GetContext(_ context.Context, dest any, query string, args ...any) error {
	switch {
	case strings.Contains(query, "information_schema.plugins"):
		status, ok := f.pluginStatus[args[0].(string)]
		if !ok {
			return sql.ErrNoRows
		}
		*(dest.(*string)) = status
		return nil
	case strings.Contains(query, "performance_schema.global_variables"):
		*(dest.(*int)) = f.enabledCount
		return nil
	case strings.Contains(query, "replication_optimize_for_static_plugin_config"):
		*(dest.(*bool)) = false
		return nil
	}
	return fmt.Errorf("unexpected get: %s", query)
}

var _ = Describe("replaceLegacySemiSyncPlugins", func() {
	Context("when INSTALL PLUGIN fails", func() {
		It("should report an incomplete migration when the install fails after its legacy uninstall", func() {
			f := &fakeSQLExecer{
				pluginStatus: map[string]string{
					"rpl_semi_sync_master": pluginStatusActive,
					"rpl_semi_sync_slave":  pluginStatusActive,
				},
				installErr: errors.New("injected install failure"),
			}

			err := replaceLegacySemiSyncPlugins(context.Background(), f)
			Expect(err).To(MatchError(ErrSemiSyncMigrationIncomplete))

			By("verifying the failing pair's legacy plugin was uninstalled")
			Expect(f.pluginStatus).NotTo(HaveKey("rpl_semi_sync_master"))

			By("verifying the remaining pair was left untouched")
			Expect(f.pluginStatus).To(HaveKeyWithValue("rpl_semi_sync_slave", pluginStatusActive))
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

			err := replaceLegacySemiSyncPlugins(context.Background(), f)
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
	Context("on an instance with only the new plugins", Ordered, func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeAll(func() {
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

	Context("after a migration interrupted between UNINSTALL and INSTALL", Ordered, func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeAll(func() {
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

	Context("when a new plugin is registered but not ACTIVE", Ordered, func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeAll(func() {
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

	Context("on an instance running the legacy plugins", Ordered, func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeAll(func() {
			db, ctx = startPluginTestMySQLD(replicaHost, replicaPort, replicaServerID)

			By("downgrading to legacy semi-sync plugins to simulate an instance initialized before the rename")
			// Init() has already installed the new plugins; remove them and install
			// the legacy ones in their place. sql_log_bin/super_read_only are
			// toggled in the same shape MigrateSemiSyncPlugins would handle.
			Expect(execAll(ctx, db,
				`SET sql_log_bin=OFF`,
				`SET GLOBAL super_read_only=OFF`,
				`SET GLOBAL replication_optimize_for_static_plugin_config=OFF`,
				`UNINSTALL PLUGIN rpl_semi_sync_replica`,
				`UNINSTALL PLUGIN rpl_semi_sync_source`,
				`INSTALL PLUGIN rpl_semi_sync_master SONAME 'semisync_master.so'`,
				`INSTALL PLUGIN rpl_semi_sync_slave SONAME 'semisync_slave.so'`,
				`SET GLOBAL replication_optimize_for_static_plugin_config=ON`,
				`SET GLOBAL super_read_only=ON`,
				`SET sql_log_bin=ON`,
			)).To(Succeed())
		})

		It("should skip the migration while source-side semi-sync is enabled", func() {
			setGlobal(ctx, db, `rpl_semi_sync_master_enabled=ON`)
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(Equal(pluginStatusActive))
			setGlobal(ctx, db, `rpl_semi_sync_master_enabled=OFF`)
		})

		It("should skip the migration while replica-side semi-sync is enabled", func() {
			setGlobal(ctx, db, `rpl_semi_sync_slave_enabled=ON`)
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_slave")).To(Equal(pluginStatusActive))
			setGlobal(ctx, db, `rpl_semi_sync_slave_enabled=OFF`)
		})

		It("should defer the uninstall when semi-sync gets enabled after the caller's check", func() {
			setGlobal(ctx, db, `rpl_semi_sync_master_enabled=ON`)
			Expect(replaceLegacySemiSyncPlugins(ctx, db)).To(MatchError(errSemiSyncInUse))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(Equal(pluginStatusActive))
			setGlobal(ctx, db, `rpl_semi_sync_master_enabled=OFF`)
		})

		It("should get refused by mysqld when installing a new plugin alongside the loaded legacy one", func() {
			setGlobal(ctx, db, `super_read_only=OFF`)
			_, err := db.ExecContext(ctx, `INSTALL PLUGIN rpl_semi_sync_source SONAME 'semisync_source.so'`)
			Expect(err).To(MatchError(ContainSubstring("rpl_semi_sync_master")))
			setGlobal(ctx, db, `super_read_only=ON`)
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
		})

		It("should be a no-op when run again", func() {
			Expect(MigrateSemiSyncPlugins(ctx, db)).To(Succeed())
		})
	})
})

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

	It("should read the wait count from the source/replica plugins", func() {
		setGlobal(ctx, db, `rpl_semi_sync_source_wait_for_replica_count=3`)
		gv, err := agent.GetMySQLGlobalVariable(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(gv.RplSemiSyncWaitForReplicaCount).To(Equal(3))
	})

	It("should read the wait count from the legacy master/slave plugins", func() {
		By("downgrading to the legacy plugins")
		Expect(execAll(ctx, db,
			`SET sql_log_bin=OFF`,
			`SET GLOBAL super_read_only=OFF`,
			`SET GLOBAL replication_optimize_for_static_plugin_config=OFF`,
			`UNINSTALL PLUGIN rpl_semi_sync_replica`,
			`UNINSTALL PLUGIN rpl_semi_sync_source`,
			`INSTALL PLUGIN rpl_semi_sync_master SONAME 'semisync_master.so'`,
			`INSTALL PLUGIN rpl_semi_sync_slave SONAME 'semisync_slave.so'`,
			`SET GLOBAL replication_optimize_for_static_plugin_config=ON`,
			`SET GLOBAL rpl_semi_sync_master_wait_for_slave_count=2`,
			`SET GLOBAL super_read_only=ON`,
			`SET sql_log_bin=ON`,
		)).To(Succeed())

		gv, err := agent.GetMySQLGlobalVariable(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(gv.RplSemiSyncWaitForReplicaCount).To(Equal(2))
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

// startPluginTestMySQLD starts a mysqld container and returns an admin
// connection to it. Cleanup is registered with DeferCleanup, so it runs when
// the calling (Ordered) container finishes.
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

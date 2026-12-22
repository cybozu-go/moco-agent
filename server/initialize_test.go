package server

import (
	"context"
	"errors"
	"path/filepath"

	mocoagent "github.com/cybozu-go/moco-agent"
	"github.com/jmoiron/sqlx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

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

var _ = Describe("initialize", func() {
	It("should create users", func() {
		By("starting MySQLd")
		StartMySQLD(replicaHost, replicaPort, replicaServerID)
		defer StopAndRemoveMySQLD(replicaHost)

		sockFile := filepath.Join(socketDir(replicaHost), "mysqld.sock")

		By("connecting with created users")
		for _, u := range Users {
			var pwd string
			switch u.name {
			case mocoagent.AdminUser:
				pwd = adminUserPassword
			case mocoagent.AgentUser:
				pwd = agentUserPassword
			case mocoagent.ReplicationUser:
				pwd = replicationUserPassword
			case mocoagent.CloneDonorUser:
				pwd = cloneDonorUserPassword
			case mocoagent.ExporterUser:
				pwd = exporterPassword
			case mocoagent.BackupUser:
				pwd = backupPassword
			case mocoagent.ReadOnlyUser:
				pwd = readOnlyPassword
			case mocoagent.WritableUser:
				pwd = writablePassword
			}
			db, err := GetMySQLConnLocalSocket(u.name, pwd, sockFile)
			Expect(err).NotTo(HaveOccurred(), "user %s cannot connect", u.name)
			err = db.Close()
			Expect(err).NotTo(HaveOccurred())
		}

		db, err := GetMySQLConnLocalSocket(mocoagent.AdminUser, adminUserPassword, sockFile)
		Expect(err).NotTo(HaveOccurred())

		By("checking if super_read_only is 1")
		var superReadOnly bool
		err = db.Get(&superReadOnly, `SELECT @@super_read_only`)
		Expect(err).NotTo(HaveOccurred())
		Expect(superReadOnly).To(BeTrue())

		By("checking if executed gtid set is empty")
		var executedGTIDSet string
		err = db.Get(&executedGTIDSet, `SELECT @@gtid_executed`)
		Expect(err).NotTo(HaveOccurred())
		Expect(executedGTIDSet).To(BeEmpty())

		By("checking active plugins in information_schema")
		for _, p := range Plugins {
			var installed bool
			err := db.Get(&installed, "SELECT COUNT(*) FROM information_schema.plugins WHERE PLUGIN_NAME=? and PLUGIN_STATUS='ACTIVE'", p.name)
			Expect(err).NotTo(HaveOccurred())
			Expect(installed).To(BeTrue(), "plugin %s not found", p.name)
		}

		By("connecting with dropped root user")
		_, err = GetMySQLConnLocalSocket("root", "", sockFile)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("InitExternal", func() {
	Context("on an instance carrying the legacy semi-sync plugins", func() {
		var db *sqlx.DB
		var ctx context.Context

		BeforeEach(func() {
			db, ctx = startPluginTestMySQLD(replicaHost, replicaPort, replicaServerID)

			By("downgrading to the legacy plugins to simulate a clone from a legacy donor")
			resetSemiSyncPlugins(ctx, db, true)
		})

		It("should replace the legacy plugins and complete the initialization", func() {
			Expect(InitExternal(ctx, db)).To(Succeed())

			By("verifying the new plugins are ACTIVE and the legacy ones are gone")
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_source")).To(Equal(pluginStatusActive))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_replica")).To(Equal(pluginStatusActive))
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_master")).To(BeEmpty())
			Expect(pluginStatus(ctx, db, "rpl_semi_sync_slave")).To(BeEmpty())

			By("verifying super_read_only was turned back ON by the initialization")
			Expect(globalBool(ctx, db, "super_read_only")).To(BeTrue())
		})
	})
})

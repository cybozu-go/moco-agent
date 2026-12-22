package server

import (
	"context"
	"path/filepath"
	"time"

	"github.com/jmoiron/sqlx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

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

package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
)

// MySQL 8.0.26 renamed the semi-sync plugins (rpl_semi_sync_master/slave ->
// rpl_semi_sync_source/replica). This file migrates instances still running
// the legacy plugins, and can be deleted — together with the
// migrateSemiSyncPlugins call and the --migrate-semi-sync-plugins flag in
// cmd/moco-agent and the MigrateSemiSyncPlugins call in InitExternal — once
// no managed cluster uses them.

// legacySemiSyncPlugins maps each semi-sync plugin to its legacy counterpart.
var legacySemiSyncPlugins = map[string]string{
	"rpl_semi_sync_source":  "rpl_semi_sync_master",
	"rpl_semi_sync_replica": "rpl_semi_sync_slave",
}

// errSemiSyncInUse is returned by shouldUninstallLegacy instead of letting
// an enabled plugin be uninstalled, which would drop the durability guarantee
// until the next reconcile. MigrateSemiSyncPlugins turns it into a deferral.
var errSemiSyncInUse = errors.New("legacy semi-sync plugin is in use (enabled)")

// ErrSemiSyncMigrationIncomplete reports that a legacy plugin was uninstalled
// but its replacement is not ACTIVE (or that could not be verified). The
// instance may have no semi-sync plugin and stay unready, so the caller
// should fail hard to get restarted and retry.
var ErrSemiSyncMigrationIncomplete = errors.New("semi-sync plugin migration incomplete")

const msgMigrationDeferred = "deferring the migration of the remaining legacy semi-sync plugins because semi-sync is enabled; it will be retried at the next agent startup while semi-sync is disabled"

// MigrateSemiSyncPlugins replaces the legacy semi-sync plugins (master/slave)
// with the new ones (source/replica), pair by pair so that at most one plugin
// is missing at any point. With no legacy plugin left and the new plugins
// ACTIVE it changes nothing.
func MigrateSemiSyncPlugins(ctx context.Context, db sqlExecer) error {
	for _, p := range Plugins {
		legacyName, ok := legacySemiSyncPlugins[p.name]
		if !ok {
			continue
		}
		if err := replaceLegacySemiSyncPlugin(ctx, db, p, legacyName); err != nil {
			if errors.Is(err, errSemiSyncInUse) {
				logr.FromContextOrDiscard(ctx).Info(msgMigrationDeferred)
				return nil
			}
			return err
		}
	}
	return nil
}

func legacySemiSyncEnabled(ctx context.Context, db sqlExecer) (bool, error) {
	var count int
	if err := db.GetContext(ctx, &count,
		`SELECT COUNT(*) FROM performance_schema.global_variables
		 WHERE VARIABLE_NAME IN ('rpl_semi_sync_master_enabled', 'rpl_semi_sync_slave_enabled') AND VARIABLE_VALUE='ON'`); err != nil {
		return false, fmt.Errorf("failed to check semi-sync state: %w", err)
	}
	return count > 0, nil
}

// replaceLegacySemiSyncPlugin uninstalls legacyName and installs newPlugin.
// The checks run before any global variable is touched, so a check-phase
// deferral and an already-migrated pair change nothing.
func replaceLegacySemiSyncPlugin(ctx context.Context, db sqlExecer, newPlugin Plugin, legacyName string) error {
	uninstallNeeded, err := shouldUninstallLegacy(ctx, db, legacyName)
	if err != nil {
		return err
	}
	newStatus, err := getPluginStatus(ctx, db, newPlugin.name)
	if err != nil {
		return err
	}
	if newStatus != "" && newStatus != pluginStatusActive {
		return fmt.Errorf("plugin %s is registered but not active (status=%s); manual intervention required", newPlugin.name, newStatus)
	}
	if !uninstallNeeded && newStatus == pluginStatusActive {
		return nil
	}

	return withSuperReadOnlyDisabled(ctx, db, func() error {
		if uninstallNeeded {
			if err := uninstallLegacySemiSyncPlugin(ctx, db, legacyName); err != nil {
				return err
			}
		}
		if err := ensurePlugin(ctx, db, newPlugin); err != nil {
			// The legacy counterpart is already gone at this point, so the
			// pair is left with no semi-sync plugin until a retry.
			return fmt.Errorf("%w: %w", ErrSemiSyncMigrationIncomplete, err)
		}
		return nil
	})
}

// shouldUninstallLegacy reports whether the legacy plugin is registered,
// returning errSemiSyncInUse instead while semi-sync is enabled. An absent
// plugin skips the enabled check, so its replacement can still be installed.
func shouldUninstallLegacy(ctx context.Context, db sqlExecer, name string) (bool, error) {
	status, err := getPluginStatus(ctx, db, name)
	if err != nil || status == "" {
		return false, err
	}
	enabled, err := legacySemiSyncEnabled(ctx, db)
	if err != nil {
		return false, err
	}
	if enabled {
		return false, errSemiSyncInUse
	}
	return true, nil
}

// uninstallLegacySemiSyncPlugin uninstalls the plugin, returning
// errSemiSyncInUse while semi-sync is enabled.
func uninstallLegacySemiSyncPlugin(ctx context.Context, db sqlExecer, name string) error {
	return withReplicationOptimizeDisabled(ctx, db, func() error {
		// Re-check right before UNINSTALL: disabling the optimization unloads
		// a plugin left DELETED by an earlier out-of-band UNINSTALL, and
		// moco-controller may have enabled semi-sync since the caller's check.
		proceed, err := shouldUninstallLegacy(ctx, db, name)
		if err != nil || !proceed {
			return err
		}
		logr.FromContextOrDiscard(ctx).Info("uninstalling legacy semi-sync plugin", "name", name)
		if _, err := db.ExecContext(ctx, fmt.Sprintf("UNINSTALL PLUGIN %s", name)); err != nil {
			return fmt.Errorf("failed to uninstall legacy plugin %s: %w", name, err)
		}
		status, err := getPluginStatus(ctx, db, name)
		if err != nil {
			// The UNINSTALL already succeeded, so the pair is left with no
			// semi-sync plugin until a retry.
			return fmt.Errorf("%w: failed to verify uninstall of %s: %w", ErrSemiSyncMigrationIncomplete, name, err)
		}
		if status != "" {
			return fmt.Errorf("legacy plugin %s is still loaded after UNINSTALL (status=%s)", name, status)
		}
		return nil
	})
}

// withReplicationOptimizeDisabled runs fn with
// replication_optimize_for_static_plugin_config turned OFF. Left ON (moco sets
// it), UNINSTALL leaves the plugin DELETED but loaded, and mysqld refuses to
// install the replacement until a restart unloads it.
func withReplicationOptimizeDisabled(ctx context.Context, db sqlExecer, fn func() error) error {
	var optimize bool
	if err := db.GetContext(ctx, &optimize, "SELECT @@global.replication_optimize_for_static_plugin_config"); err != nil {
		return fmt.Errorf("failed to get replication_optimize_for_static_plugin_config: %w", err)
	}
	if optimize {
		if _, err := db.ExecContext(ctx, "SET GLOBAL replication_optimize_for_static_plugin_config=OFF"); err != nil {
			return fmt.Errorf("failed to disable replication_optimize_for_static_plugin_config: %w", err)
		}
		defer func() {
			restoreCtx, cancel := restoreContext(ctx)
			defer cancel()
			if _, err := db.ExecContext(restoreCtx, "SET GLOBAL replication_optimize_for_static_plugin_config=ON"); err != nil {
				logr.FromContextOrDiscard(ctx).Error(err, "failed to re-enable replication_optimize_for_static_plugin_config")
			}
		}()
	}
	return fn()
}

// withSuperReadOnlyDisabled runs fn with super_read_only turned OFF so that fn
// can execute administrative statements on a read-only instance.
func withSuperReadOnlyDisabled(ctx context.Context, db sqlExecer, fn func() error) error {
	var superReadOnly bool
	if err := db.GetContext(ctx, &superReadOnly, "SELECT @@global.super_read_only"); err != nil {
		return fmt.Errorf("failed to get super_read_only: %w", err)
	}
	if superReadOnly {
		if _, err := db.ExecContext(ctx, "SET GLOBAL super_read_only=OFF"); err != nil {
			return fmt.Errorf("failed to disable super_read_only: %w", err)
		}
		defer func() {
			restoreCtx, cancel := restoreContext(ctx)
			defer cancel()
			// Re-enable super_read_only unless moco-controller has made the
			// instance writable (read_only=OFF) in the meantime. One statement,
			// so that no check-then-set gap exists.
			if _, err := db.ExecContext(restoreCtx, "SET GLOBAL super_read_only=@@global.read_only"); err != nil {
				logr.FromContextOrDiscard(ctx).Error(err, "failed to re-enable super_read_only")
			}
		}()
	}
	return fn()
}

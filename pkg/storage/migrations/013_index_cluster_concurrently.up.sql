-- Builds the index that serves the per-cluster namespace reads. CONCURRENTLY lets syncs keep recording
-- while it builds; a plain build held the table against every read and write for the whole build (about 13
-- seconds at 11 million records). It cannot run in a transaction, and golang-migrate sends a file as one
-- request, so this file holds this one statement and nothing else. If the build fails it leaves an INVALID
-- index and the database dirty; see the upgrade guide.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_cost_actuals_cluster_deployment_namespace
    ON cost_actuals (cluster, deployment_namespace, measured_at DESC);

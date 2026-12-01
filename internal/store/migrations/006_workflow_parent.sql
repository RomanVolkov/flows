ALTER TABLE workflow_runs ADD COLUMN parent_node_id TEXT REFERENCES nodes(id) ON DELETE CASCADE;
CREATE INDEX workflow_runs_parent_idx ON workflow_runs(parent_node_id);

-- Each revision describes the members of one role on one Stream. Keep the
-- revision after removing the last member so stale dialogs cannot regrant it.
CREATE TABLE iam_stream_assignment (
    role_id BIGINT NOT NULL REFERENCES sys_role_info(id) ON DELETE CASCADE,
    node_id TEXT NOT NULL,
    stream_id TEXT NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    principals JSONB NOT NULL CHECK (jsonb_typeof(principals) = 'array'),
    PRIMARY KEY (role_id, node_id, stream_id)
);

-- Derive scoped operations from current IAM permissions on every read. A
-- Stream action includes the ability to open that specific Stream.
CREATE VIEW iam_assignable_stream_role AS
SELECT r.id, r.name, to_jsonb(array_remove(ARRAY[
    'read'::text,
    CASE WHEN bool_or(ri.resource_key = 'uns.stream.manage') THEN 'edit' END,
    CASE WHEN bool_or(ri.resource_key = 'uns.stream.deploy') THEN 'deploy' END,
    CASE WHEN bool_or(ri.resource_key = 'uns.stream.execute') THEN 'execute' END
], NULL)) AS actions
FROM sys_role_info r
JOIN sys_role_resource rr ON rr.role_id = r.id AND rr.deleted_time = 0
JOIN sys_resource_info ri ON ri.id = rr.resource_id AND ri.deleted_time = 0 AND ri.enabled = 1
WHERE r.deleted_time = 0 AND r.status = 1 AND lower(r.code) NOT IN ('admin','builder','operator')
  AND ri.resource_key IN ('uns.stream','uns.stream.manage','uns.stream.deploy','uns.stream.execute')
GROUP BY r.id, r.name;

CREATE VIEW fleet_effective_stream_grant AS
SELECT g.role_id, g.principal_type, g.principal_id, g.node_id, g.stream_ids, r.actions
FROM fleet_engineer_grant g JOIN fleet_engineer_role r ON r.id = g.role_id
UNION ALL
SELECT 'iam:' || a.role_id, member."principalType", member."principalId", a.node_id,
       jsonb_build_array(a.stream_id), r.actions
FROM iam_stream_assignment a
JOIN iam_assignable_stream_role r ON r.id = a.role_id
CROSS JOIN LATERAL jsonb_to_recordset(a.principals) AS member("principalType" text, "principalId" text);

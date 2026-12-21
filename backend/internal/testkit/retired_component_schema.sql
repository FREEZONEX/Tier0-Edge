-- Historical AI Provider, Anchor, and Vision schema for their isolated tests.

CREATE TABLE IF NOT EXISTS sys_ai_provider_config (
    id BIGSERIAL PRIMARY KEY,
    workspace_id BIGINT NOT NULL DEFAULT 1,
    name VARCHAR(100) NOT NULL,
    provider VARCHAR(32) NOT NULL DEFAULT 'openai_compatible',
    base_url VARCHAR(512) NOT NULL,
    model VARCHAR(128) NOT NULL DEFAULT '',
    api_key_ciphertext TEXT NOT NULL,
    key_suffix VARCHAR(16) NOT NULL DEFAULT '',
    embedding_mode VARCHAR(16) NOT NULL DEFAULT 'inherit',
    embedding_base_url VARCHAR(512) NOT NULL DEFAULT '',
    embedding_api_key_ciphertext TEXT NOT NULL DEFAULT '',
    embedding_key_suffix VARCHAR(16) NOT NULL DEFAULT '',
    embedding_model VARCHAR(128) NOT NULL DEFAULT '',
    is_default BOOLEAN NOT NULL DEFAULT false,
    enabled BOOLEAN NOT NULL DEFAULT true,
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sys_ai_provider_config_name
    ON sys_ai_provider_config(workspace_id, name, deleted_time);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sys_ai_provider_config_default
    ON sys_ai_provider_config(workspace_id) WHERE is_default = true AND enabled = true AND deleted_time = 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_sys_ai_provider_config_singleton
    ON sys_ai_provider_config(workspace_id) WHERE deleted_time = 0;
CREATE INDEX IF NOT EXISTS idx_sys_ai_provider_config_workspace
    ON sys_ai_provider_config(workspace_id, enabled, deleted_time);

-- Anchor 模型库
CREATE TABLE IF NOT EXISTS anchor_model (
    id BIGSERIAL PRIMARY KEY,
    name VARCHAR(255) NOT NULL,
    origin_file VARCHAR(512) NOT NULL DEFAULT '',
    file_asset_id BIGINT NOT NULL DEFAULT 0,
    thumbnail_asset_id BIGINT NOT NULL DEFAULT 0,
    file_size BIGINT NOT NULL DEFAULT 0,
    nodes_json JSONB NOT NULL DEFAULT '[]',
    status SMALLINT NOT NULL DEFAULT 2,
    error_msg TEXT NOT NULL DEFAULT '',
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_anchor_model_name ON anchor_model(name);
CREATE INDEX IF NOT EXISTS idx_anchor_model_created ON anchor_model(created_time);

CREATE TABLE IF NOT EXISTS anchor_instance (
    id BIGSERIAL PRIMARY KEY,
    model_id BIGINT NOT NULL,
    name VARCHAR(255) NOT NULL,
    uns_node_id VARCHAR(128) NOT NULL DEFAULT '',
    topic VARCHAR(512) NOT NULL DEFAULT '',
    binding_json JSONB NOT NULL DEFAULT '{}',
    height REAL NOT NULL DEFAULT 0,
    status SMALLINT NOT NULL DEFAULT 2,
    error_msg TEXT NOT NULL DEFAULT '',
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_anchor_instance_model ON anchor_instance(model_id);
CREATE INDEX IF NOT EXISTS idx_anchor_instance_created ON anchor_instance(created_time);

CREATE TABLE IF NOT EXISTS anchor_scene (
    id BIGSERIAL PRIMARY KEY,
    name VARCHAR(255) NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    config_json JSONB NOT NULL DEFAULT '{}',
    thumbnail_asset_id BIGINT NOT NULL DEFAULT 0,
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_anchor_scene_created ON anchor_scene(created_time);

CREATE TABLE IF NOT EXISTS anchor_scene_item (
    id BIGSERIAL PRIMARY KEY,
    scene_id BIGINT NOT NULL,
    instance_id BIGINT NOT NULL,
    placement_json JSONB NOT NULL DEFAULT '{}',
    sort INT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_anchor_scene_item_scene ON anchor_scene_item(scene_id);
CREATE INDEX IF NOT EXISTS idx_anchor_scene_item_instance ON anchor_scene_item(instance_id);

-- 视频摄像头与接入通道
CREATE TABLE IF NOT EXISTS sys_video_camera (
    id BIGSERIAL PRIMARY KEY,
    camera_code VARCHAR(128) NOT NULL,
    name VARCHAR(128) NOT NULL,
    location VARCHAR(256) NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    status SMALLINT NOT NULL DEFAULT 1,
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_sys_video_camera_code_deleted
    ON sys_video_camera(camera_code, deleted_time);
CREATE INDEX IF NOT EXISTS idx_sys_video_camera_name ON sys_video_camera(name);

CREATE TABLE IF NOT EXISTS sys_video_channel (
    id BIGSERIAL PRIMARY KEY,
    camera_id BIGINT NOT NULL,
    channel_code VARCHAR(128) NOT NULL,
    transport VARCHAR(32) NOT NULL,
    source_url TEXT NOT NULL DEFAULT '',
    credential_ciphertext TEXT NOT NULL DEFAULT '',
    rtp_type VARCHAR(16) NOT NULL DEFAULT 'tcp',
    app VARCHAR(64) NOT NULL DEFAULT 'live',
    stream VARCHAR(128) NOT NULL,
    live_status VARCHAR(32) NOT NULL DEFAULT 'unknown',
    resolution VARCHAR(32) NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    last_tested_at TIMESTAMPTZ,
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_sys_video_channel_code_deleted
    ON sys_video_channel(channel_code, deleted_time);
CREATE INDEX IF NOT EXISTS idx_sys_video_channel_camera_deleted
    ON sys_video_channel(camera_id, deleted_time);

CREATE TABLE IF NOT EXISTS sys_vision_algorithm (
    id BIGSERIAL PRIMARY KEY,
    algorithm_code VARCHAR(128) NOT NULL,
    name VARCHAR(128) NOT NULL,
    source VARCHAR(16) NOT NULL DEFAULT 'custom',
    algo_type VARCHAR(32) NOT NULL DEFAULT 'object_detection',
    description TEXT NOT NULL DEFAULT '',
    scene VARCHAR(256) NOT NULL DEFAULT '',
    labels TEXT NOT NULL DEFAULT '[]',
    default_output TEXT NOT NULL DEFAULT '[]',
    model_format VARCHAR(16) NOT NULL DEFAULT 'onnx',
    model_status VARCHAR(16) NOT NULL DEFAULT 'missing',
    model_file VARCHAR(256) NOT NULL DEFAULT '',
    model_key VARCHAR(512) NOT NULL DEFAULT '',
    model_error TEXT NOT NULL DEFAULT '',
    model_id BIGINT NOT NULL DEFAULT 0,
    definition TEXT NOT NULL DEFAULT '{}',
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_sys_vision_algorithm_code_deleted
    ON sys_vision_algorithm(algorithm_code, deleted_time);
CREATE INDEX IF NOT EXISTS idx_sys_vision_algorithm_source ON sys_vision_algorithm(source);

CREATE TABLE IF NOT EXISTS sys_vision_task (
    id BIGSERIAL PRIMARY KEY,
    name VARCHAR(128) NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    camera_ids TEXT NOT NULL DEFAULT '[]',
    algorithm_id BIGINT NOT NULL DEFAULT 0,
    output_categories TEXT NOT NULL DEFAULT '[]',
    config TEXT NOT NULL DEFAULT '{}',
    status VARCHAR(16) NOT NULL DEFAULT 'stopped',
    desired_status VARCHAR(16) NOT NULL DEFAULT 'stopped',
    observed_status VARCHAR(16) NOT NULL DEFAULT 'stopped',
    observed_reason TEXT NOT NULL DEFAULT '',
    last_heartbeat_at TIMESTAMPTZ,
    processed_frames BIGINT NOT NULL DEFAULT 0,
    detected_objects BIGINT NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    uns_topic VARCHAR(512) NOT NULL DEFAULT '',
    last_run_at TIMESTAMPTZ,
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_sys_vision_task_status ON sys_vision_task(status);
CREATE INDEX IF NOT EXISTS idx_sys_vision_task_desired ON sys_vision_task(desired_status);
CREATE INDEX IF NOT EXISTS idx_sys_vision_task_algorithm ON sys_vision_task(algorithm_id);

CREATE TABLE IF NOT EXISTS sys_vision_worker (
    id BIGSERIAL PRIMARY KEY,
    worker_id VARCHAR(128) NOT NULL,
    url VARCHAR(512) NOT NULL DEFAULT '',
    capabilities TEXT NOT NULL DEFAULT '{}',
    status VARCHAR(16) NOT NULL DEFAULT 'offline',
    last_seen_at TIMESTAMPTZ,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_sys_vision_worker_worker_id ON sys_vision_worker(worker_id);

CREATE TABLE IF NOT EXISTS sys_vision_job_assignment (
    task_id BIGINT PRIMARY KEY,
    worker_id VARCHAR(128) NOT NULL DEFAULT '',
    worker_task_id VARCHAR(128) NOT NULL DEFAULT '',
    generation INT NOT NULL DEFAULT 1,
    state VARCHAR(16) NOT NULL DEFAULT 'assigned',
    last_error TEXT NOT NULL DEFAULT '',
    assigned_at TIMESTAMPTZ,
    verified_at TIMESTAMPTZ,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_sys_vision_job_assignment_worker ON sys_vision_job_assignment(worker_id);

CREATE TABLE IF NOT EXISTS sys_vision_latest_result (
    task_id BIGINT NOT NULL,
    camera_id BIGINT NOT NULL,
    event_id VARCHAR(256) NOT NULL DEFAULT '',
    payload TEXT NOT NULL DEFAULT '{}',
    object_count INT NOT NULL DEFAULT 0,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (task_id, camera_id)
);

CREATE TABLE IF NOT EXISTS sys_vision_alarm (
    id BIGSERIAL PRIMARY KEY,
    task_id BIGINT NOT NULL DEFAULT 0,
    camera_id BIGINT NOT NULL DEFAULT 0,
    algorithm_code VARCHAR(128) NOT NULL DEFAULT '',
    alarm_type VARCHAR(64) NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT '',
    payload TEXT NOT NULL DEFAULT '{}',
    event_id VARCHAR(256) NOT NULL DEFAULT '',
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_sys_vision_alarm_task ON sys_vision_alarm(task_id);
CREATE INDEX IF NOT EXISTS idx_sys_vision_alarm_created ON sys_vision_alarm(created_time DESC);

CREATE TABLE IF NOT EXISTS sys_vision_publish_outbox (
    id BIGSERIAL PRIMARY KEY,
    topic VARCHAR(512) NOT NULL,
    payload TEXT NOT NULL DEFAULT '{}',
    status VARCHAR(16) NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    event_id VARCHAR(256) NOT NULL DEFAULT '',
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_sys_vision_outbox_status ON sys_vision_publish_outbox(status);

CREATE TABLE IF NOT EXISTS sys_vision_event (
    id BIGSERIAL PRIMARY KEY,
    task_id BIGINT NOT NULL DEFAULT 0,
    camera_id BIGINT NOT NULL DEFAULT 0,
    algorithm_code VARCHAR(128) NOT NULL DEFAULT '',
    event_type VARCHAR(16) NOT NULL DEFAULT 'alarm',
    event_name VARCHAR(128) NOT NULL DEFAULT '',
    level VARCHAR(16) NOT NULL DEFAULT 'warning',
    message TEXT NOT NULL DEFAULT '',
    result_content TEXT NOT NULL DEFAULT '[]',
    payload TEXT NOT NULL DEFAULT '{}',
    screenshot_asset_id BIGINT NOT NULL DEFAULT 0,
    event_id VARCHAR(256) NOT NULL DEFAULT '',
    uns_topic VARCHAR(512) NOT NULL DEFAULT '',
    retention VARCHAR(16) NOT NULL DEFAULT 'permanent',
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0,
    review_status VARCHAR(24) NOT NULL DEFAULT 'pending',
    review_revision BIGINT NOT NULL DEFAULT 0,
    reviewed_by BIGINT NOT NULL DEFAULT 0,
    reviewed_time TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_sys_vision_event_created ON sys_vision_event(created_time DESC);
CREATE INDEX IF NOT EXISTS idx_sys_vision_event_task ON sys_vision_event(task_id);
CREATE INDEX IF NOT EXISTS idx_sys_vision_event_camera ON sys_vision_event(camera_id);
CREATE INDEX IF NOT EXISTS idx_sys_vision_event_name ON sys_vision_event(event_name);

CREATE TABLE IF NOT EXISTS sys_vision_model (
    id BIGSERIAL PRIMARY KEY,
    model_code VARCHAR(128) NOT NULL,
    name VARCHAR(128) NOT NULL DEFAULT '',
    version VARCHAR(32) NOT NULL DEFAULT '1.0.0',
    source VARCHAR(16) NOT NULL DEFAULT 'custom',
    format VARCHAR(16) NOT NULL DEFAULT 'onnx',
    file_name VARCHAR(256) NOT NULL DEFAULT '',
    storage_key VARCHAR(512) NOT NULL DEFAULT '',
    sha256 VARCHAR(64) NOT NULL DEFAULT '',
    size_bytes BIGINT NOT NULL DEFAULT 0,
    license VARCHAR(64) NOT NULL DEFAULT '',
    source_url VARCHAR(512) NOT NULL DEFAULT '',
    model_type VARCHAR(32) NOT NULL DEFAULT '',
    input_width INT NOT NULL DEFAULT 640,
    input_height INT NOT NULL DEFAULT 640,
    labels TEXT NOT NULL DEFAULT '[]',
    preprocess TEXT NOT NULL DEFAULT '{}',
    status VARCHAR(16) NOT NULL DEFAULT 'available',
    error_message TEXT NOT NULL DEFAULT '',
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_time BIGINT NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_sys_vision_model_code ON sys_vision_model(model_code, deleted_time);

INSERT INTO sys_vision_algorithm
    (algorithm_code, name, source, algo_type, description, labels, default_output, model_status)
VALUES
    ('object_detection', 'Object Detection', 'builtin', 'object_detection',
     'Detects people and common objects with labels, boxes, and confidence scores.',
     '["person"]', '["person"]', 'missing'),
    ('hard_hat', 'Helmet Detection', 'builtin', 'helmet',
     'Detects whether workers are wearing helmets and outputs violation alerts.',
     '["person","helmet","no_helmet"]', '["person","helmet","no_helmet"]', 'missing'),
    ('static_delimitation_area', 'Area Intrusion', 'builtin', 'intrusion',
     'Detects people entering a restricted ROI and outputs an intrusion alert state.',
     '["person"]', '["intrusion"]', 'missing'),
    ('line_counting', 'Line Counting', 'builtin', 'line_counting',
     'Tracks targets crossing a counting line and reports cumulative in/out counts.',
     '["person"]', '["in","out"]', 'missing')
ON CONFLICT (algorithm_code, deleted_time) DO NOTHING;

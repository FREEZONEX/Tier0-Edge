-- 只记录服务端可信 Native App 身份；保留旧 Project/App 字段，不改写历史自报 sender_id。
ALTER TABLE sys_notify_message_request ADD COLUMN IF NOT EXISTS sender_native_app_id VARCHAR(36) NOT NULL DEFAULT '';
ALTER TABLE sys_notify_message ADD COLUMN IF NOT EXISTS sender_native_app_id VARCHAR(36) NOT NULL DEFAULT '';

-- 历史记录只有在可信 API Key 与真实 Native 安装记录匹配时才补快照。
UPDATE sys_notify_message_request r
SET sender_native_app_id = a.app_id, sender_name = a.name
FROM sys_api_key k JOIN native_app_installation a ON a.app_id = k.app_id
WHERE r.key_id = k.id AND r.sender_native_app_id = ''
  AND a.app_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$';
UPDATE sys_notify_message m
SET sender_native_app_id = r.sender_native_app_id, sender_name = r.sender_name
FROM sys_notify_message_request r
WHERE m.notify_request_id = r.id AND m.sender_native_app_id = '' AND r.sender_native_app_id <> '';

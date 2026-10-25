-- Credential-free inventory of the StarMesh New API fork. This is a SELECT,
-- executed inside one REPEATABLE READ, READ ONLY transaction by both the CLI
-- and its emitted psql script. Never export entire rows, option values outside
-- the monetary allowlist, password hashes, API keys, request bodies or URLs.
SELECT jsonb_build_object(
  'format', 'newapi-inventory-v1',
  'observed_at', transaction_timestamp(),
  'database', current_database(),
  'schema', {{schema_literal}},
  'read_only', current_setting('transaction_read_only') = 'on',
  'isolation', current_setting('transaction_isolation'),
  'row_counts', {{table_counts}},
  'unclassified_tables', COALESCE((
    SELECT jsonb_agg(tablename ORDER BY tablename)
    FROM pg_tables
    WHERE schemaname = {{schema_literal}} AND tablename NOT IN ({{table_names}})
  ), '[]'::jsonb),
  'wallet', (
    SELECT jsonb_build_object(
      'users', count(*),
      'quota', COALESCE(sum(quota), 0)::text,
      'principal_quota', COALESCE(sum(principal_quota), 0)::text,
      'used_quota', COALESCE(sum(used_quota), 0)::text,
      'min_quota', COALESCE(min(quota), 0)::text,
      'max_quota', COALESCE(max(quota), 0)::text,
      'negative_balances', count(*) FILTER (WHERE quota < 0),
      'negative_principal', count(*) FILTER (WHERE principal_quota < 0),
      'principal_above_balance', count(*) FILTER (WHERE principal_quota > quota),
      'users_with_principal', count(*) FILTER (WHERE principal_quota <> 0),
      'deleted_users', count(*) FILTER (WHERE deleted_at IS NOT NULL),
      'deleted_quota', COALESCE(sum(quota) FILTER (WHERE deleted_at IS NOT NULL), 0)::text
    ) FROM {{schema}}.users
  ),
  'wallet_rows', COALESCE((
    SELECT jsonb_agg(jsonb_build_object(
      'user_id', id, 'quota', quota::text,
      'principal_quota', principal_quota::text, 'used_quota', used_quota::text,
      'deleted', deleted_at IS NOT NULL
    ) ORDER BY id) FROM {{schema}}.users
  ), '[]'::jsonb),
  'identity', (
    SELECT jsonb_build_object(
      'live_users', count(*),
      'administrators', count(*) FILTER (WHERE role >= 10),
      'disabled', count(*) FILTER (WHERE status <> 1),
      'missing_email', count(*) FILTER (WHERE btrim(COALESCE(email, '')) = ''),
      'non_bcrypt_passwords', count(*) FILTER (WHERE password !~ '^\$2[aby]\$[0-9]{2}\$[./A-Za-z0-9]{53}$'),
      'invited_users', count(*) FILTER (WHERE inviter_id > 0),
      'historical_referral_quota', COALESCE(sum(aff_history), 0),
      'oauth_bound_users', count(*) FILTER (WHERE
        COALESCE(github_id, '') <> '' OR COALESCE(discord_id, '') <> '' OR
        COALESCE(oidc_id, '') <> '' OR COALESCE(wechat_id, '') <> '' OR
        COALESCE(telegram_id, '') <> '' OR COALESCE(linux_do_id, '') <> ''),
      'duplicate_email_groups', (
        SELECT count(*) FROM (
          SELECT lower(btrim(email)) FROM {{schema}}.users
          WHERE deleted_at IS NULL AND btrim(COALESCE(email, '')) <> ''
          GROUP BY lower(btrim(email)) HAVING count(*) > 1
        ) duplicates
      )
    ) FROM {{schema}}.users WHERE deleted_at IS NULL
  ),
  'tokens', (
    SELECT jsonb_build_object(
      'live', count(*),
      'disabled', count(*) FILTER (WHERE status <> 1),
      'unlimited', count(*) FILTER (WHERE unlimited_quota),
      'finite_exhausted', count(*) FILTER (WHERE NOT unlimited_quota AND remain_quota <= 0),
      'model_restricted', count(*) FILTER (WHERE model_limits_enabled),
      'ip_restricted', count(*) FILTER (WHERE btrim(COALESCE(allow_ips, '')) <> ''),
      'automatic_groups', count(*) FILTER (WHERE "group" = 'auto'),
      'cross_group_retry', count(*) FILTER (WHERE cross_group_retry),
      'explicit_auto_groups', count(*) FILTER (WHERE COALESCE(auto_groups, '') NOT IN ('', '[]', 'null')),
      'expired', count(*) FILTER (WHERE expired_time > 0 AND expired_time < extract(epoch FROM transaction_timestamp())),
      'orphaned', count(*) FILTER (WHERE NOT EXISTS (
        SELECT 1 FROM {{schema}}.users u WHERE u.id = user_id AND u.deleted_at IS NULL
      ))
    ) FROM {{schema}}.tokens WHERE deleted_at IS NULL
  ),
  'channels', COALESCE((
    SELECT jsonb_agg(jsonb_build_object(
      'id', id, 'type', type, 'status', status,
      'priority', COALESCE(priority, 0), 'weight', COALESCE(weight, 0),
      'group_count', cardinality(string_to_array("group", ',')),
      'model_count', cardinality(string_to_array(models, ',')),
      'has_model_mapping', COALESCE(model_mapping, '') NOT IN ('', '{}', 'null'),
      'has_status_mapping', COALESCE(status_code_mapping, '') NOT IN ('', '{}', 'null'),
      'has_param_override', COALESCE(param_override, '') NOT IN ('', '{}', 'null'),
      'has_header_override', COALESCE(header_override, '') NOT IN ('', '{}', 'null'),
      'has_settings', COALESCE(setting, '') NOT IN ('', '{}', 'null') OR COALESCE(settings, '') NOT IN ('', '{}', 'null'),
      'multi_key', COALESCE((channel_info::jsonb ->> 'is_multi_key')::boolean, false),
      'has_organization', COALESCE(open_ai_organization, '') <> ''
    ) ORDER BY id) FROM {{schema}}.channels
  ), '[]'::jsonb),
  'task_states', COALESCE((
    SELECT jsonb_object_agg(state, n) FROM (
      SELECT COALESCE(status, '<null>') AS state, count(*) AS n FROM {{schema}}.tasks GROUP BY status
    ) s
  ), '{}'::jsonb),
  'payment_states', COALESCE((
    SELECT jsonb_object_agg(state, n) FROM (
      SELECT COALESCE(payment_provider, '<null>') || '/' || COALESCE(status, '<null>') AS state, count(*) AS n
      FROM {{schema}}.top_ups GROUP BY payment_provider, status
    ) s
  ), '{}'::jsonb),
  'active_subscriptions', (SELECT count(*) FROM {{schema}}.user_subscriptions WHERE status = 'active'),
  'monetary_options', COALESCE((
    SELECT jsonb_object_agg(key, value) FROM {{schema}}.options
    WHERE key IN ('QuotaPerUnit', 'USDExchangeRate', 'Price', 'QuotaDisplayType')
  ), '{}'::jsonb),
  'option_keys', COALESCE((SELECT jsonb_agg(key ORDER BY key) FROM {{schema}}.options), '[]'::jsonb)
);

-- The Sub2API ledger treats existing numeric balances and usage amounts as CNY.
-- Rename only the currency-bearing identifiers; values, NULLs, defaults and
-- numeric precision are preserved by PostgreSQL's column rename.
DO $$
DECLARE
    relation_name text;
    old_column text;
BEGIN
    FOREACH relation_name IN ARRAY ARRAY['groups', 'user_subscriptions', 'user_platform_quotas'] LOOP
        FOR old_column IN
            SELECT column_name FROM information_schema.columns
            WHERE table_schema = current_schema() AND table_name = relation_name
              AND column_name IN ('daily_limit_usd', 'weekly_limit_usd', 'monthly_limit_usd',
                                  'daily_usage_usd', 'weekly_usage_usd', 'monthly_usage_usd')
            ORDER BY column_name
        LOOP
            EXECUTE format('ALTER TABLE %I RENAME COLUMN %I TO %I',
                           relation_name, old_column, replace(old_column, '_usd', '_cny'));
        END LOOP;
    END LOOP;
END $$;

COMMENT ON COLUMN groups.daily_limit_cny IS 'Daily subscription limit in CNY';
COMMENT ON COLUMN groups.weekly_limit_cny IS 'Weekly subscription limit in CNY';
COMMENT ON COLUMN groups.monthly_limit_cny IS 'Monthly subscription limit in CNY';
COMMENT ON COLUMN user_subscriptions.daily_usage_cny IS 'Daily subscription usage in CNY';
COMMENT ON COLUMN user_subscriptions.weekly_usage_cny IS 'Weekly subscription usage in CNY';
COMMENT ON COLUMN user_subscriptions.monthly_usage_cny IS 'Monthly subscription usage in CNY';
COMMENT ON COLUMN user_platform_quotas.daily_limit_cny IS 'Daily per-platform usage limit in CNY';
COMMENT ON COLUMN user_platform_quotas.weekly_limit_cny IS 'Weekly per-platform usage limit in CNY';
COMMENT ON COLUMN user_platform_quotas.monthly_limit_cny IS 'Monthly per-platform usage limit in CNY';
COMMENT ON COLUMN user_platform_quotas.daily_usage_cny IS 'Daily per-platform usage in CNY';
COMMENT ON COLUMN user_platform_quotas.weekly_usage_cny IS 'Weekly per-platform usage in CNY';
COMMENT ON COLUMN user_platform_quotas.monthly_usage_cny IS 'Monthly per-platform usage in CNY';

-- These are station-owned prices/charges, not external processor currencies.
UPDATE subscription_plans SET currency = 'CNY' WHERE currency IS DISTINCT FROM 'CNY';
ALTER TABLE subscription_plans ALTER COLUMN currency SET DEFAULT 'CNY';
UPDATE batch_image_jobs SET currency = 'CNY' WHERE currency IS DISTINCT FROM 'CNY';
ALTER TABLE batch_image_jobs ALTER COLUMN currency SET DEFAULT 'CNY';

-- Subscription payment now uses the native CNY plan price directly.
DELETE FROM settings WHERE key = 'SUBSCRIPTION_USD_TO_CNY_RATE';

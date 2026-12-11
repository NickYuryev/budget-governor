-- Tell gateways the moment budgets or keys change, so a cap change or a
-- revoked key applies to the next request instead of after a cache timer.
-- The gateway LISTENs on bg_config_changed; the payload is the table name.
CREATE OR REPLACE FUNCTION notify_config_change() RETURNS trigger AS $$
BEGIN
    PERFORM pg_notify('bg_config_changed', TG_TABLE_NAME);
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER budgets_notify_change
    AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON budgets
    FOR EACH STATEMENT EXECUTE FUNCTION notify_config_change();

CREATE TRIGGER api_keys_notify_change
    AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON api_keys
    FOR EACH STATEMENT EXECUTE FUNCTION notify_config_change();

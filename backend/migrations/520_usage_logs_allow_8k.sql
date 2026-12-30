-- Extend only the image tier set. Keep both video exceptions and avoid a full historical scan.
DO $$
DECLARE rule text;
BEGIN
  SELECT pg_get_constraintdef(oid) INTO STRICT rule FROM pg_constraint
  WHERE conrelid='usage_logs'::regclass AND conname='usage_logs_image_billing_size_check';
  IF position('''8K''' in rule) = 0 THEN
    IF position('''4K''::character varying' in rule) = 0 THEN RAISE EXCEPTION 'Unexpected usage image tier rule'; END IF;
    rule := replace(rule, '''4K''::character varying', '''4K''::character varying, ''8K''::character varying');
    EXECUTE 'ALTER TABLE usage_logs DROP CONSTRAINT usage_logs_image_billing_size_check, ADD CONSTRAINT usage_logs_image_billing_size_check ' || rule;
  END IF;
END $$;

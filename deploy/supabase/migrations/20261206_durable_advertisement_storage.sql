-- D2.3a: Durable advertisement storage and image-only advertisement model.
-- Refuses unexpected existing custom advertisement records rather than silently discarding them.

BEGIN;

DO $$
DECLARE
    unexpected_ads_count INTEGER;
    c_name TEXT;
BEGIN
    SELECT COUNT(*) INTO unexpected_ads_count
    FROM public.ads
    WHERE id NOT IN ('ad-quick-easy', 'ad-high-quality', 'ad-skip-queue');

    IF unexpected_ads_count > 0 THEN
        RAISE EXCEPTION 'D2.3a migration refused: found % unexpected custom advertisement record(s) in public.ads; manual review required', unexpected_ads_count;
    END IF;

    DELETE FROM public.ads
    WHERE id IN ('ad-quick-easy', 'ad-high-quality', 'ad-skip-queue');

    -- Replace legacy custom gradient/single-image columns with dual image-only columns.
    ALTER TABLE public.ads
        DROP COLUMN IF EXISTS description,
        DROP COLUMN IF EXISTS ad_type,
        DROP COLUMN IF EXISTS image_url,
        DROP COLUMN IF EXISTS gradient_c0,
        DROP COLUMN IF EXISTS gradient_c1,
        DROP COLUMN IF EXISTS gradient_c2,
        ADD COLUMN IF NOT EXISTS mobile_image_url TEXT NOT NULL DEFAULT '',
        ADD COLUMN IF NOT EXISTS kiosk_image_url TEXT NOT NULL DEFAULT '';

    -- Extend document_artifacts.kind CHECK constraint to include AD_IMAGE.
    SELECT con.conname INTO c_name
    FROM pg_constraint con
    JOIN pg_class rel ON rel.oid = con.conrelid
    JOIN pg_namespace nsp ON nsp.oid = rel.relnamespace
    WHERE nsp.nspname = 'public'
      AND rel.relname = 'document_artifacts'
      AND con.contype = 'c'
      AND pg_get_constraintdef(con.oid) LIKE '%ORDER_JOB_PDF%';

    IF c_name IS NOT NULL THEN
        EXECUTE format('ALTER TABLE public.document_artifacts DROP CONSTRAINT %I', c_name);
    END IF;

    ALTER TABLE public.document_artifacts
        ADD CONSTRAINT document_artifacts_kind_check
        CHECK (kind IN ('ORDER_JOB_PDF', 'CONVERSION_SOURCE', 'CONVERSION_RESULT', 'AD_IMAGE'));
END $$;

COMMIT;

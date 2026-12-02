-- Diffusion serving is a third modality of the SGLang engine (ADR-084):
-- the same `sglang serve` dispatching to a second server that implements no
-- API key and refuses the typed knobs it does not know.
--
-- Postgres cannot drop an enum value, so the type is recreated rather than
-- extended: the Down then has a type to go back to. The key column becomes
-- nullable exactly for that modality — a key the server would never check
-- is a credential that lies (ADR-084 §4).

-- +goose Up
ALTER TYPE inference_modality RENAME TO inference_modality_old;
CREATE TYPE inference_modality AS ENUM ('text', 'omni', 'diffusion');
ALTER TABLE models ALTER COLUMN modality DROP DEFAULT;
ALTER TABLE models ALTER COLUMN modality TYPE inference_modality
    USING modality::text::inference_modality;
ALTER TABLE models ALTER COLUMN modality SET DEFAULT 'text';
DROP TYPE inference_modality_old;

ALTER TABLE models ALTER COLUMN api_key_enc DROP NOT NULL;
ALTER TABLE models ADD CONSTRAINT models_diffusion_has_no_key CHECK (
    (modality = 'diffusion') = (api_key_enc IS NULL)
);

-- +goose Down
DELETE FROM models WHERE modality = 'diffusion';
ALTER TABLE models DROP CONSTRAINT models_diffusion_has_no_key;
ALTER TABLE models ALTER COLUMN api_key_enc SET NOT NULL;
ALTER TYPE inference_modality RENAME TO inference_modality_new;
CREATE TYPE inference_modality AS ENUM ('text', 'omni');
ALTER TABLE models ALTER COLUMN modality DROP DEFAULT;
ALTER TABLE models ALTER COLUMN modality TYPE inference_modality
    USING modality::text::inference_modality;
ALTER TABLE models ALTER COLUMN modality SET DEFAULT 'text';
DROP TYPE inference_modality_new;

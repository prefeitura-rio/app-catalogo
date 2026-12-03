-- +goose Up
-- Alinha o legado já sincronizado da Carta de Serviços ao contrato novo do
-- Salesforce, sem esperar o full sync que a subida de cartaSyncVersion ("3")
-- dispara:
--   * costNotes e serviceDeadlineNotes saem de source_data->'info' (as chaves
--     foram removidas do contrato; o conteúdo é descartado de propósito);
--   * costValueText passa a existir (null quando ausente), como no payload novo;
--   * o custo "A combinar" foi descontinuado: vira "Pago" com costValue null,
--     costValueText "Pendente Edição - SUBTD" (o mesmo valor que o Salesforce
--     gravou na migração dos artigos) e isFree false, tanto em source_data
--     quanto na tag. Sem isso o /carta devolveria cost "A combinar" até o full,
--     e PropagateHierarchyLabels, que remonta as tags a partir de
--     source_data->'info'->>'cost', traria a tag antiga de volta.
-- O trigger de search_vector recalcula a busca a partir das tags.
UPDATE catalog_items
SET
    source_data = CASE
        WHEN jsonb_typeof(source_data) = 'object'
         AND jsonb_typeof(source_data->'info') = 'object'
        THEN jsonb_set(
            source_data,
            '{info}',
            CASE
                WHEN source_data->'info'->>'cost' = 'A combinar'
                THEN ((source_data->'info') - ARRAY['costNotes', 'serviceDeadlineNotes'])
                     || jsonb_build_object(
                            'cost', 'Pago'::text,
                            'costValue', 'null'::jsonb,
                            'costValueText', 'Pendente Edição - SUBTD'::text,
                            'isFree', false)
                ELSE (jsonb_build_object('costValueText', 'null'::jsonb)
                      || ((source_data->'info') - ARRAY['costNotes', 'serviceDeadlineNotes']))
            END,
            false)
        ELSE source_data
    END,
    tags = ARRAY_REPLACE(tags, 'A combinar', 'Pago'),
    updated_at = NOW()
WHERE source = 'salesforce'
  AND (
    'A combinar' = ANY(tags)
    OR (
        jsonb_typeof(source_data) = 'object'
        AND jsonb_typeof(source_data->'info') = 'object'
        AND (
            jsonb_exists(source_data->'info', 'costNotes')
            OR jsonb_exists(source_data->'info', 'serviceDeadlineNotes')
            OR NOT jsonb_exists(source_data->'info', 'costValueText')
            OR source_data->'info'->>'cost' = 'A combinar'
        )
    )
  );

-- +goose Down
-- Sem reversão: o conteúdo das observações é descartado e "A combinar" deixou de
-- existir na fonte. O full sync regrava source_data e tags a partir do Salesforce.
SELECT 1;

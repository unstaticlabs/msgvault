CREATE OR REPLACE FUNCTION usl_prune_unowned_ocr() RETURNS TRIGGER AS $$
BEGIN
    -- Serialize concurrent last-reference removal for the same extraction.
    -- The subsequent statement sees the committed occurrence deletions.
    PERFORM 1 FROM usl_legacy_ocr_chunks WHERE extraction_id = OLD.extraction_id
    ORDER BY chunk_key FOR UPDATE;
    DELETE FROM usl_legacy_ocr_chunks
    WHERE extraction_id = OLD.extraction_id
      AND NOT EXISTS (
          SELECT 1 FROM usl_legacy_ocr_occurrences WHERE extraction_id = OLD.extraction_id
      );
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;
CREATE OR REPLACE TRIGGER trg_usl_prune_unowned_ocr AFTER DELETE ON usl_legacy_ocr_occurrences
FOR EACH ROW EXECUTE FUNCTION usl_prune_unowned_ocr();

CREATE TRIGGER IF NOT EXISTS trg_usl_prune_unowned_ocr AFTER DELETE ON usl_legacy_ocr_occurrences
BEGIN
    DELETE FROM usl_legacy_ocr_chunks
    WHERE extraction_id = OLD.extraction_id
      AND NOT EXISTS (
          SELECT 1 FROM usl_legacy_ocr_occurrences WHERE extraction_id = OLD.extraction_id
      );
END;

-- NULL requests one full registry read for people mirrored before this release.
ALTER TABLE hub_people ADD COLUMN working_pages TEXT CHECK (working_pages IS NULL OR json_valid(working_pages));
INSERT INTO schema_docs(tbl, col, description) VALUES
  ('hub_people', 'working_pages', 'Рабочие страницы человека из реестра Hub, JSON-массив названий страниц');

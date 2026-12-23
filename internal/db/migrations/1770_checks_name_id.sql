-- v_checks and the «failing since» lookup take the last run of a check by its id.
CREATE INDEX IF NOT EXISTS checks_name_id ON checks(name, id);

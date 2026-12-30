-- Names this database, so that a data folder is never used with another one:
-- content that no row refers to is deleted.
CREATE TABLE installation (id uuid NOT NULL);
INSERT INTO installation VALUES (gen_random_uuid());
GRANT SELECT ON installation TO specter_app;

-- The app must not connect as a superuser: superusers bypass row-level security.
CREATE ROLE app LOGIN PASSWORD 'local-only';
CREATE DATABASE golden OWNER app;

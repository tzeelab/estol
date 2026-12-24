-- What a request handler with a race does: read, decide, then write. The lock is missing (SELECT ... FOR UPDATE).
BEGIN;
SELECT uses_left FROM coupons WHERE code = 'WELCOME' \gset
\if :uses_left > 0
INSERT INTO redemptions (code) VALUES ('WELCOME');
UPDATE coupons SET uses_left = :uses_left - 1 WHERE code = 'WELCOME';
\endif
COMMIT;

-- The same handler with the lock: the second request waits here, then sees uses_left = 0.
BEGIN;
SELECT uses_left FROM coupons WHERE code = 'WELCOME' FOR UPDATE \gset
\if :uses_left > 0
INSERT INTO redemptions (code) VALUES ('WELCOME');
UPDATE coupons SET uses_left = :uses_left - 1 WHERE code = 'WELCOME';
\endif
COMMIT;

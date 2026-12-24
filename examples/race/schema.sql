CREATE TABLE coupons (code text PRIMARY KEY, uses_left int NOT NULL);
CREATE TABLE redemptions (id bigserial PRIMARY KEY, code text NOT NULL REFERENCES coupons);
INSERT INTO coupons VALUES ('WELCOME', 1);

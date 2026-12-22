-- 0009：會話身份來源。OIDC 登入的會話記錄 auth_method='oidc' 與 IdP 回報的 sub/email，
-- 供「目前登入方式」顯示與日後審計；既有會話沿用預設值 'local'。

ALTER TABLE sessions ADD COLUMN auth_method TEXT NOT NULL DEFAULT 'local';
ALTER TABLE sessions ADD COLUMN subject TEXT;
ALTER TABLE sessions ADD COLUMN email TEXT;

-- 共有メール側でのログインのID。共有メールから「このログインを終わらせた」と知らされたときに使う。
ALTER TABLE sessions ADD COLUMN sso_sid TEXT NOT NULL DEFAULT '';

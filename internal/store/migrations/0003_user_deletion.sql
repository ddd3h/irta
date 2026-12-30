-- 削除した利用者。公開済みの版と監査ログは変えられず、利用者の行を参照しているので、行は残してログインの情報だけを消す。
ALTER TABLE users ADD COLUMN deleted_at TEXT;

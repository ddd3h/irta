-- 日時はすべてUTCの RFC 3339 形式 (2026-01-02T03:04:05Z) の文字列で持つ。

CREATE TABLE users (
    id                   INTEGER PRIMARY KEY,
    username             TEXT NOT NULL COLLATE NOCASE UNIQUE,
    display_name         TEXT NOT NULL,
    affiliation          TEXT NOT NULL DEFAULT '',
    role                 TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member')),
    state                TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'pending', 'disabled')),
    password_hash        TEXT NOT NULL DEFAULT '',
    must_change_password INTEGER NOT NULL DEFAULT 0,
    external_id          TEXT UNIQUE, -- 共有メールの利用者は webmail:<ID>。このサーバーだけの利用者は NULL
    created_at           TEXT NOT NULL,
    last_login_at        TEXT
) STRICT;

-- Cookieの値そのものは保存せず、SHA-256だけを持つ。
CREATE TABLE sessions (
    token_hash   TEXT PRIMARY KEY,
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at   TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    ip           TEXT NOT NULL DEFAULT '',
    user_agent   TEXT NOT NULL DEFAULT ''
) STRICT, WITHOUT ROWID;
CREATE INDEX sessions_user ON sessions(user_id);

CREATE TABLE categories (
    id      INTEGER PRIMARY KEY,
    slug    TEXT NOT NULL UNIQUE,
    name    TEXT NOT NULL,
    name_en TEXT NOT NULL DEFAULT '',
    sort    INTEGER NOT NULL DEFAULT 0,
    active  INTEGER NOT NULL DEFAULT 1
) STRICT;

CREATE TABLE fields (
    id      INTEGER PRIMARY KEY,
    slug    TEXT NOT NULL UNIQUE,
    name    TEXT NOT NULL,
    name_en TEXT NOT NULL DEFAULT '',
    sort    INTEGER NOT NULL DEFAULT 0,
    active  INTEGER NOT NULL DEFAULT 1
) STRICT;

-- 年ごとの採番。発行のたびに増やし、減らすことはない。
CREATE TABLE id_counters (
    year     INTEGER PRIMARY KEY,
    last_seq INTEGER NOT NULL
) STRICT;

-- 文書。public_id は初回公開で決まり、公開前の下書きでは NULL。
CREATE TABLE papers (
    id                INTEGER PRIMARY KEY,
    year              INTEGER,
    seq               INTEGER,
    public_id         TEXT UNIQUE,
    owner_id          INTEGER NOT NULL REFERENCES users(id),
    visibility        TEXT NOT NULL DEFAULT 'internal' CHECK (visibility IN ('internal', 'restricted')),
    latest_version_id INTEGER REFERENCES versions(id),
    latest_version    INTEGER NOT NULL DEFAULT 0,
    created_at        TEXT NOT NULL,
    published_at      TEXT,
    revised_at        TEXT,
    withdrawn_at      TEXT,
    withdrawn_by      INTEGER REFERENCES users(id),
    withdrawn_reason  TEXT NOT NULL DEFAULT '',
    UNIQUE (year, seq),
    CHECK ((public_id IS NULL) = (year IS NULL)),
    CHECK ((public_id IS NULL) = (seq IS NULL)),
    CHECK ((public_id IS NULL) = (published_at IS NULL)),
    CHECK ((public_id IS NULL) = (latest_version_id IS NULL)),
    CHECK (withdrawn_at IS NULL OR public_id IS NOT NULL)
) STRICT;
CREATE INDEX papers_owner ON papers(owner_id);
CREATE INDEX papers_published ON papers(published_at) WHERE public_id IS NOT NULL;
CREATE INDEX papers_revised ON papers(revised_at) WHERE latest_version > 1;

-- 限定公開の文書と下書きを、投稿者・著者のほかに読める人。
CREATE TABLE paper_access (
    paper_id INTEGER NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
    user_id  INTEGER NOT NULL REFERENCES users(id),
    PRIMARY KEY (paper_id, user_id)
) STRICT, WITHOUT ROWID;

-- 版。version_no が NULL の行は下書き。公開すると番号が付き、以後は書き換えられない。
CREATE TABLE versions (
    id            INTEGER PRIMARY KEY,
    paper_id      INTEGER NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
    version_no    INTEGER,
    status        TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'preprint', 'reviewed', 'accepted')),
    title         TEXT NOT NULL DEFAULT '',
    title_en      TEXT NOT NULL DEFAULT '',
    abstract      TEXT NOT NULL DEFAULT '',
    lang          TEXT NOT NULL DEFAULT 'ja' CHECK (lang IN ('ja', 'en', 'other')),
    category_id   INTEGER REFERENCES categories(id),
    doi           TEXT NOT NULL DEFAULT '',
    revision_note TEXT NOT NULL DEFAULT '',
    submitter_id  INTEGER NOT NULL REFERENCES users(id),
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    published_at  TEXT,
    rev           INTEGER NOT NULL DEFAULT 1,
    file_path     TEXT NOT NULL DEFAULT '',
    file_name     TEXT NOT NULL DEFAULT '',
    file_size     INTEGER NOT NULL DEFAULT 0,
    file_sha256   TEXT NOT NULL DEFAULT '',
    UNIQUE (paper_id, version_no),
    CHECK ((version_no IS NULL) = (status = 'draft')),
    CHECK ((version_no IS NULL) = (published_at IS NULL)),
    CHECK (version_no IS NULL OR (title <> '' AND category_id IS NOT NULL AND file_path <> '' AND length(file_sha256) = 64))
) STRICT;
-- 同じ文書の下書きは同時に1つまで。
CREATE UNIQUE INDEX versions_one_draft ON versions(paper_id) WHERE version_no IS NULL;
CREATE INDEX versions_category ON versions(category_id);

CREATE TABLE version_authors (
    version_id  INTEGER NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
    position    INTEGER NOT NULL,
    name        TEXT NOT NULL,
    name_key    TEXT NOT NULL,
    affiliation TEXT NOT NULL DEFAULT '',
    user_id     INTEGER REFERENCES users(id),
    PRIMARY KEY (version_id, position)
) STRICT, WITHOUT ROWID;
CREATE INDEX version_authors_key ON version_authors(name_key);
CREATE INDEX version_authors_user ON version_authors(user_id) WHERE user_id IS NOT NULL;

CREATE TABLE version_fields (
    version_id INTEGER NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
    field_id   INTEGER NOT NULL REFERENCES fields(id),
    PRIMARY KEY (version_id, field_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX version_fields_field ON version_fields(field_id);

CREATE TABLE version_tags (
    version_id INTEGER NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
    position   INTEGER NOT NULL,
    tag        TEXT NOT NULL,
    tag_key    TEXT NOT NULL,
    PRIMARY KEY (version_id, tag_key)
) STRICT, WITHOUT ROWID;
CREATE INDEX version_tags_key ON version_tags(tag_key);

-- 社内文書の引用。cited_version が NULL なら版を指定しない引用。
CREATE TABLE version_citations (
    version_id     INTEGER NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
    position       INTEGER NOT NULL,
    cited_paper_id INTEGER NOT NULL REFERENCES papers(id),
    cited_version  INTEGER,
    PRIMARY KEY (version_id, position)
) STRICT, WITHOUT ROWID;
CREATE INDEX version_citations_cited ON version_citations(cited_paper_id);

CREATE TABLE version_related (
    version_id       INTEGER NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
    position         INTEGER NOT NULL,
    related_paper_id INTEGER NOT NULL REFERENCES papers(id),
    PRIMARY KEY (version_id, position)
) STRICT, WITHOUT ROWID;
CREATE INDEX version_related_paper ON version_related(related_paper_id);

CREATE TABLE version_references (
    version_id INTEGER NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
    position   INTEGER NOT NULL,
    body       TEXT NOT NULL,
    PRIMARY KEY (version_id, position)
) STRICT, WITHOUT ROWID;

CREATE TABLE version_repos (
    version_id INTEGER NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
    position   INTEGER NOT NULL,
    url        TEXT NOT NULL,
    PRIMARY KEY (version_id, position)
) STRICT, WITHOUT ROWID;

-- 最新版の検索用文字列。全角・半角と大文字・小文字をそろえてある。
CREATE TABLE paper_search (
    paper_id INTEGER PRIMARY KEY REFERENCES papers(id) ON DELETE CASCADE,
    title    TEXT NOT NULL,
    authors  TEXT NOT NULL,
    abstract TEXT NOT NULL,
    keywords TEXT NOT NULL
) STRICT;

CREATE TABLE audit_log (
    id      INTEGER PRIMARY KEY,
    at      TEXT NOT NULL,
    user_id INTEGER REFERENCES users(id),
    action  TEXT NOT NULL,
    target  TEXT NOT NULL DEFAULT '',
    detail  TEXT NOT NULL DEFAULT '',
    ip      TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX audit_log_target ON audit_log(target);

-- 通知の控え。投稿と同じトランザクションで積み、送信の成否は投稿に影響しない。
CREATE TABLE notifications (
    id         INTEGER PRIMARY KEY,
    event      TEXT NOT NULL CHECK (event IN ('new', 'revised', 'withdrawn')),
    version_id INTEGER NOT NULL REFERENCES versions(id),
    state      TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'failed', 'skipped')),
    attempts   INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT;
CREATE INDEX notifications_state ON notifications(state);

-- ここから、公開済みの記録を守るトリガー。アプリの不具合や手作業のSQLからも守る。

CREATE TRIGGER papers_id_fixed BEFORE UPDATE OF year, seq, public_id, published_at ON papers
WHEN OLD.public_id IS NOT NULL
 AND (NEW.public_id IS NOT OLD.public_id OR NEW.year IS NOT OLD.year OR NEW.seq IS NOT OLD.seq OR NEW.published_at IS NOT OLD.published_at)
BEGIN SELECT RAISE(ABORT, 'issued id is immutable'); END;

CREATE TRIGGER papers_keep BEFORE DELETE ON papers WHEN OLD.public_id IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published paper cannot be deleted'); END;

CREATE TRIGGER id_counters_forward BEFORE UPDATE ON id_counters WHEN NEW.last_seq < OLD.last_seq OR NEW.year <> OLD.year
BEGIN SELECT RAISE(ABORT, 'id counter cannot go back'); END;

CREATE TRIGGER id_counters_keep BEFORE DELETE ON id_counters
BEGIN SELECT RAISE(ABORT, 'id counter cannot be deleted'); END;

-- 公開後に変えられるのは status だけ。
CREATE TRIGGER versions_fixed BEFORE UPDATE OF id, paper_id, version_no, title, title_en, abstract, lang, category_id, doi,
    revision_note, submitter_id, created_at, published_at, file_path, file_name, file_size, file_sha256 ON versions
WHEN OLD.version_no IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;

CREATE TRIGGER versions_keep BEFORE DELETE ON versions WHEN OLD.version_no IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version cannot be deleted'); END;

CREATE TRIGGER audit_log_fixed BEFORE UPDATE ON audit_log
BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END;
CREATE TRIGGER audit_log_keep BEFORE DELETE ON audit_log
BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END;

CREATE TRIGGER version_authors_insert BEFORE INSERT ON version_authors
WHEN (SELECT version_no FROM versions WHERE id = NEW.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_authors_update BEFORE UPDATE ON version_authors
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_authors_delete BEFORE DELETE ON version_authors
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_fields_insert BEFORE INSERT ON version_fields
WHEN (SELECT version_no FROM versions WHERE id = NEW.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_fields_update BEFORE UPDATE ON version_fields
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_fields_delete BEFORE DELETE ON version_fields
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_tags_insert BEFORE INSERT ON version_tags
WHEN (SELECT version_no FROM versions WHERE id = NEW.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_tags_update BEFORE UPDATE ON version_tags
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_tags_delete BEFORE DELETE ON version_tags
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_citations_insert BEFORE INSERT ON version_citations
WHEN (SELECT version_no FROM versions WHERE id = NEW.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_citations_update BEFORE UPDATE ON version_citations
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_citations_delete BEFORE DELETE ON version_citations
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_related_insert BEFORE INSERT ON version_related
WHEN (SELECT version_no FROM versions WHERE id = NEW.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_related_update BEFORE UPDATE ON version_related
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_related_delete BEFORE DELETE ON version_related
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_references_insert BEFORE INSERT ON version_references
WHEN (SELECT version_no FROM versions WHERE id = NEW.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_references_update BEFORE UPDATE ON version_references
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_references_delete BEFORE DELETE ON version_references
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_repos_insert BEFORE INSERT ON version_repos
WHEN (SELECT version_no FROM versions WHERE id = NEW.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_repos_update BEFORE UPDATE ON version_repos
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;
CREATE TRIGGER version_repos_delete BEFORE DELETE ON version_repos
WHEN (SELECT version_no FROM versions WHERE id = OLD.version_id) IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'published version is immutable'); END;

INSERT INTO categories (slug, name, name_en, sort) VALUES
    ('research-paper',      '研究論文',             'Research Paper',      10),
    ('technical-report',    '技術報告',             'Technical Report',    20),
    ('research-note',       '研究ノート',           'Research Note',       30),
    ('design-proposal',     '設計提案',             'Design Proposal',     40),
    ('experimental-report', '実験報告',             'Experimental Report', 50),
    ('negative-results',    '否定的結果・失敗報告', 'Negative Results',    60),
    ('reproduction-report', '追試・再現性検証',     'Reproduction Report', 70),
    ('survey',              '調査・レビュー',       'Survey',              80),
    ('postmortem',          '障害分析',             'Postmortem',          90),
    ('other',               'その他',               'Other',              100);

INSERT INTO fields (slug, name, name_en, sort) VALUES
    ('machine-learning',     '機械学習・AI',       'Machine Learning and AI',    10),
    ('data-science',         'データ分析・統計',   'Data Science and Statistics', 20),
    ('distributed-systems',  '分散システム',       'Distributed Systems',        30),
    ('databases',            'データベース',       'Databases',                  40),
    ('software-engineering', 'ソフトウェア工学',   'Software Engineering',       50),
    ('infrastructure',       'インフラ・運用',     'Infrastructure and Operations', 60),
    ('security',             'セキュリティ',       'Security',                   70),
    ('hci',                  'UI・ユーザー体験',   'Human-Computer Interaction', 80),
    ('interdisciplinary',    '分野横断・その他',   'Interdisciplinary',          90);

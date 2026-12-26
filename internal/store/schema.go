package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"strings"
	"sync"

	"github.com/mozillazg/go-pinyin"
)

// randomID returns 16 random bytes as hex, matching the application id format.
func randomID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}

// Migrate applies the full idempotent schema (base tables, indexes, triggers,
// functions and the default image_secret setting) in dependency order.
func Migrate(db *Database) error {
	steps := []func(*Database) error{
		baseSchema,
		extraSchema,
		memberSchema,
		playbackActivitySchema,
		browseSchema,
		tmdbSchema,
		postgresSchema,
		versionsSchema,
		initialsSchema,
		loginSchema,
	}
	for _, step := range steps {
		if e := step(db); e != nil {
			return e
		}
	}
	return nil
}

func baseSchema(db *Database) error {
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS settings(k TEXT PRIMARY KEY,v TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS users(id TEXT PRIMARY KEY,name TEXT UNIQUE NOT NULL ,hash TEXT NOT NULL,admin BIGINT NOT NULL DEFAULT 0,first_admin BIGINT NOT NULL DEFAULT 0,max_devices BIGINT NOT NULL DEFAULT 2);
 CREATE TABLE IF NOT EXISTS tokens(hash TEXT PRIMARY KEY,user_id TEXT REFERENCES users(id) ON DELETE CASCADE,device TEXT NOT NULL,expires BIGINT NOT NULL);
 CREATE TABLE IF NOT EXISTS api_keys(id TEXT PRIMARY KEY,name TEXT NOT NULL,hash TEXT UNIQUE NOT NULL,created BIGINT NOT NULL,scopes TEXT NOT NULL DEFAULT 'read,user,scan');
 ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS scopes TEXT NOT NULL DEFAULT 'read,user,scan';
 CREATE TABLE IF NOT EXISTS libraries(id TEXT PRIMARY KEY,name TEXT NOT NULL,path TEXT UNIQUE NOT NULL,kind TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'idle',scanned BIGINT NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '',count BIGINT NOT NULL DEFAULT 0,duration DOUBLE PRECISION NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS items(id TEXT PRIMARY KEY,lib TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,parent TEXT NOT NULL,name TEXT NOT NULL,kind TEXT NOT NULL,path TEXT UNIQUE NOT NULL,url TEXT NOT NULL DEFAULT '',overview TEXT NOT NULL DEFAULT '',poster TEXT NOT NULL DEFAULT '',year BIGINT NOT NULL DEFAULT 0,season BIGINT NOT NULL DEFAULT 0,episode BIGINT NOT NULL DEFAULT 0,mtime BIGINT NOT NULL DEFAULT 0,size BIGINT NOT NULL DEFAULT 0,seen TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS items_lib_name ON items(lib,name,id);
 CREATE INDEX IF NOT EXISTS items_parent_name ON items(parent,name,id);
 CREATE INDEX IF NOT EXISTS items_kind ON items(kind);
 CREATE INDEX IF NOT EXISTS items_seen ON items(lib,seen);
 CREATE TABLE IF NOT EXISTS plays(user_id TEXT REFERENCES users(id) ON DELETE CASCADE,device TEXT NOT NULL,item TEXT NOT NULL,updated BIGINT NOT NULL,PRIMARY KEY(user_id,device));
 CREATE TABLE IF NOT EXISTS userdata(user_id TEXT REFERENCES users(id) ON DELETE CASCADE,item TEXT REFERENCES items(id) ON DELETE CASCADE,position BIGINT NOT NULL DEFAULT 0,played BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(user_id,item));`)
	return e
}

func extraSchema(db *Database) error {
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS user_playback(user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,allowed BIGINT NOT NULL DEFAULT 1);
 CREATE TABLE IF NOT EXISTS library_order(library_id TEXT PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,position BIGINT NOT NULL);
 CREATE TABLE IF NOT EXISTS resume_activity(user_id TEXT REFERENCES users(id) ON DELETE CASCADE,item TEXT REFERENCES items(id) ON DELETE CASCADE,updated BIGINT NOT NULL,PRIMARY KEY(user_id,item));
 CREATE TABLE IF NOT EXISTS media_probe(item TEXT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,source TEXT NOT NULL,data TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS media_probe_source_idx ON media_probe(source);
 CREATE TABLE IF NOT EXISTS media_display_names(item TEXT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,name TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS covers(id TEXT PRIMARY KEY,mime TEXT NOT NULL,data BYTEA NOT NULL);
 CREATE TABLE IF NOT EXISTS user_folder_policy(user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,enable_all BIGINT NOT NULL DEFAULT 0,folders TEXT NOT NULL DEFAULT '[]',updated BIGINT NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS collections(id TEXT PRIMARY KEY,name TEXT NOT NULL,created BIGINT NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS collection_items(collection_id TEXT NOT NULL REFERENCES collections(id) ON DELETE CASCADE,item_id TEXT NOT NULL REFERENCES items(id) ON DELETE CASCADE,position BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(collection_id,item_id));`)
	return e
}

func memberSchema(db *Database) error {
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS member_profile(
 user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
 expire_at BIGINT NOT NULL DEFAULT 0,
 disabled BIGINT NOT NULL DEFAULT 0,
 qq TEXT NOT NULL DEFAULT '',
 created BIGINT NOT NULL DEFAULT 0);`)
	return e
}

func playbackActivitySchema(db *Database) error {
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS playbackactivity(
 id BIGSERIAL PRIMARY KEY,
 userid TEXT NOT NULL DEFAULT '',
 username TEXT NOT NULL DEFAULT '',
 itemid TEXT NOT NULL DEFAULT '',
 itemname TEXT NOT NULL DEFAULT '',
 playduration BIGINT NOT NULL DEFAULT 0,
 datecreated TEXT NOT NULL DEFAULT '',
 client TEXT NOT NULL DEFAULT '',
 clientname TEXT NOT NULL DEFAULT '',
 devicename TEXT NOT NULL DEFAULT '',
 remoteendpoint TEXT NOT NULL DEFAULT '',
 itemtype TEXT NOT NULL DEFAULT '',
 location TEXT NOT NULL DEFAULT '',
 isp TEXT NOT NULL DEFAULT '');
 CREATE INDEX IF NOT EXISTS playbackactivity_date ON playbackactivity(datecreated);
 CREATE INDEX IF NOT EXISTS playbackactivity_user ON playbackactivity(userid,datecreated);
 CREATE INDEX IF NOT EXISTS playbackactivity_item ON playbackactivity(itemid);`)
	return e
}

func browseSchema(db *Database) error {
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS item_metadata(item TEXT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,data TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS item_people(item TEXT REFERENCES items(id) ON DELETE CASCADE,person TEXT,name TEXT,role TEXT,type TEXT,thumb TEXT,PRIMARY KEY(item,person,type));
 CREATE INDEX IF NOT EXISTS people_person ON item_people(person);
 CREATE TABLE IF NOT EXISTS actor_image_failures(person TEXT PRIMARY KEY, path TEXT NOT NULL, expires BIGINT NOT NULL);`)
	if e == nil {
		_, e = db.Exec("INSERT INTO settings(k,v) VALUES('image_secret',?) ON CONFLICT DO NOTHING", randomID()+randomID())
	}
	return e
}

func tmdbSchema(db *Database) error {
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS tmdb_cache(
 key TEXT PRIMARY KEY,
 data TEXT NOT NULL,
 updated BIGINT NOT NULL,
 expires BIGINT NOT NULL);
CREATE INDEX IF NOT EXISTS tmdb_cache_expires ON tmdb_cache(expires);
CREATE TABLE IF NOT EXISTS tmdb_items(
 item TEXT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,
 media TEXT NOT NULL DEFAULT '',
 tmdb_id BIGINT NOT NULL DEFAULT 0,
 poster TEXT NOT NULL DEFAULT '',
 backdrop TEXT NOT NULL DEFAULT '',
 still TEXT NOT NULL DEFAULT '',
 year BIGINT NOT NULL DEFAULT 0,
 overview TEXT NOT NULL DEFAULT '',
 updated BIGINT NOT NULL DEFAULT 0,
 applied BIGINT NOT NULL DEFAULT 0,
 failed_until BIGINT NOT NULL DEFAULT 0);`)
	return e
}

func postgresSchema(db *Database) error {
	_, e := db.Exec(`
 CREATE EXTENSION IF NOT EXISTS pg_trgm;
 CREATE TABLE IF NOT EXISTS scan_snapshots(lib TEXT PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,data TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS item_genres(item TEXT NOT NULL REFERENCES items(id) ON DELETE CASCADE,genre TEXT NOT NULL,PRIMARY KEY(item,genre));
 CREATE INDEX IF NOT EXISTS genres_genre_item ON item_genres(genre,item);
 CREATE OR REPLACE FUNCTION sync_item_genres() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
 DELETE FROM item_genres WHERE item=NEW.item;
 INSERT INTO item_genres(item,genre) SELECT NEW.item,value FROM jsonb_array_elements_text(COALESCE(NULLIF(NEW.data::jsonb->'Genres','null'::jsonb),'[]'::jsonb)) AS g(value) ON CONFLICT DO NOTHING;
 RETURN NEW;
 END $$;
 CREATE OR REPLACE TRIGGER metadata_genres_sync AFTER INSERT OR UPDATE OF data ON item_metadata FOR EACH ROW EXECUTE FUNCTION sync_item_genres();
 CREATE UNIQUE INDEX IF NOT EXISTS users_name_ci ON users(lower(name));
 CREATE INDEX IF NOT EXISTS items_name_id ON items(name,id);
 CREATE INDEX IF NOT EXISTS items_kind_name_id ON items(kind,name,id);
 CREATE INDEX IF NOT EXISTS items_lib_kind_name_id ON items(lib,kind,name,id);
 CREATE INDEX IF NOT EXISTS items_parent_kind_name_id ON items(parent,kind,name,id);
 CREATE INDEX IF NOT EXISTS items_mtime_id ON items(mtime,id);
 CREATE INDEX IF NOT EXISTS items_lib_mtime_id ON items(lib,mtime,id);
 CREATE INDEX IF NOT EXISTS items_kind_mtime_id ON items(kind,mtime,id);
 CREATE INDEX IF NOT EXISTS items_lib_kind_mtime_id ON items(lib,kind,mtime,id);
 CREATE INDEX IF NOT EXISTS items_parent_mtime_id ON items(parent,mtime,id);
 CREATE INDEX IF NOT EXISTS items_year_id ON items(year,id);
 CREATE INDEX IF NOT EXISTS items_lib_year_id ON items(lib,year,id);
 CREATE INDEX IF NOT EXISTS items_kind_year_id ON items(kind,year,id);
 CREATE INDEX IF NOT EXISTS items_lib_kind_year_id ON items(lib,kind,year,id);
 CREATE INDEX IF NOT EXISTS items_parent_year_id ON items(parent,year,id);
 CREATE INDEX IF NOT EXISTS items_parent_episode_id ON items(parent,season,episode,id);
 CREATE INDEX IF NOT EXISTS items_lib_episode_id ON items(lib,season,episode,id);
 CREATE INDEX IF NOT EXISTS items_kind_episode_id ON items(kind,season,episode,id);
 CREATE INDEX IF NOT EXISTS items_name_search ON items USING gin(name gin_trgm_ops);
 CREATE INDEX IF NOT EXISTS items_lib_id ON items(lib,id);
 CREATE INDEX IF NOT EXISTS items_lib_poster ON items(lib,name,id) WHERE poster<>'';
 CREATE INDEX IF NOT EXISTS people_name_person ON item_people(name,person,item);
 CREATE INDEX IF NOT EXISTS people_person_item ON item_people(person,item);
 CREATE INDEX IF NOT EXISTS userdata_played ON userdata(user_id,item) WHERE played=1;
 CREATE INDEX IF NOT EXISTS userdata_resume ON userdata(user_id,item) WHERE position>0 AND played=0;
 CREATE INDEX IF NOT EXISTS userdata_item ON userdata(item);
 CREATE INDEX IF NOT EXISTS resume_user_updated ON resume_activity(user_id,updated DESC,item DESC);
 CREATE INDEX IF NOT EXISTS resume_item ON resume_activity(item);
 CREATE INDEX IF NOT EXISTS tokens_user ON tokens(user_id);
 CREATE INDEX IF NOT EXISTS tokens_expires ON tokens(expires);
 CREATE INDEX IF NOT EXISTS plays_updated ON plays(updated);
 CREATE INDEX IF NOT EXISTS metadata_genres ON item_metadata USING gin((data::jsonb->'Genres'));
 CREATE INDEX IF NOT EXISTS metadata_tmdb ON item_metadata((data::jsonb->>'TMDB')) WHERE data::jsonb->>'TMDB' IS NOT NULL;
 ALTER TABLE item_people SET (autovacuum_vacuum_scale_factor=0.05,autovacuum_analyze_scale_factor=0.02);
 ALTER TABLE item_metadata SET (autovacuum_vacuum_scale_factor=0.05,autovacuum_analyze_scale_factor=0.02);
 ALTER TABLE items SET (autovacuum_vacuum_scale_factor=0.02,autovacuum_analyze_scale_factor=0.01);
 `)
	return e
}

func versionsSchema(db *Database) error {
	_, e := db.Exec(`CREATE OR REPLACE FUNCTION media_version_key_v2(k text,p text,n text,y bigint,s bigint,ep bigint,i text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE AS '
 SELECT CASE WHEN k NOT IN (''Movie'',''Episode'',''Series'',''Season'') THEN ''id:''||i
 WHEN k IN (''Episode'',''Season'') AND ((k=''Episode'' AND ep<=0) OR substring(p from ''[{]tmdb(?:id)?-([0-9]+)[}]'') IS NULL) THEN ''id:''||i
 ELSE k||'':''||COALESCE(''tmdb:''||substring(p from ''[{]tmdb(?:id)?-([0-9]+)[}]''),CASE WHEN y>0 THEN ''name:''||lower(trim(n))||'':''||y::text ELSE ''id:''||i END)||CASE WHEN k=''Episode'' THEN '':''||s::text||'':''||ep::text WHEN k=''Season'' THEN '':''||s::text ELSE '''' END END';
 CREATE INDEX IF NOT EXISTS items_version_key_v2 ON items(media_version_key_v2(kind,path,name,year,season,episode,id));`)
	return e
}

var initialsOnce sync.Once
var initialsSQL string

// initialsSchema builds the pinyin initial translation table on first use and
// installs the indexed initials expressions. Unknown characters stay searchable
// as written; polyphones use dictionary order.
func initialsSchema(db *Database) error {
	initialsOnce.Do(func() {
		var han, latin strings.Builder
		opts := pinyin.NewArgs()
		opts.Style = pinyin.FirstLetter
		for ch := rune(0x3400); ch <= 0x9fff; ch++ {
			values := pinyin.SinglePinyin(ch, opts)
			if len(values) > 0 && len(values[0]) == 1 && values[0][0] >= 'a' && values[0][0] <= 'z' {
				han.WriteRune(ch)
				latin.WriteString(values[0])
			}
		}
		initialsSQL = "CREATE OR REPLACE FUNCTION media_initials(n text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE AS 'SELECT lower(translate(n,''" + han.String() + "'',''" + latin.String() + "''))'; CREATE INDEX IF NOT EXISTS items_initials_search ON items USING gin(media_initials(name) gin_trgm_ops); CREATE INDEX IF NOT EXISTS items_initials_prefix ON items(media_initials(name) text_pattern_ops);"
	})
	tx, e := db.DB.Begin()
	if e != nil {
		return e
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			log.Printf("rollback initials schema: %v", err)
		}
	}()
	if _, e = tx.Exec("SET LOCAL statement_timeout='5min'"); e != nil {
		return e
	}
	if _, e = tx.Exec(initialsSQL); e != nil {
		return e
	}
	return tx.Commit()
}

func loginSchema(db *Database) error {
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS user_logins(user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE, last_login BIGINT NOT NULL)`)
	return e
}

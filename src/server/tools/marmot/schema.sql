CREATE TABLE agent_conversations(
  session TEXT PRIMARY KEY NOT NULL REFERENCES sessions(id),
  profile TEXT NOT NULL,
  conversation TEXT NOT NULL,
  token TEXT NOT NULL
, through INTEGER, used INTEGER, size INTEGER);
CREATE TABLE agent_worktree_caches (
  worktree TEXT PRIMARY KEY REFERENCES worktrees(id) ON DELETE CASCADE,
  device INTEGER NOT NULL,
  inode INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE artifact_errors (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 artifact TEXT NOT NULL,
 version INTEGER NOT NULL,
 at INTEGER NOT NULL,
 message TEXT NOT NULL,
 source TEXT NOT NULL,
 line INTEGER NOT NULL,
 column INTEGER NOT NULL,
 stack TEXT NOT NULL
);
CREATE TABLE artifact_files (
 hash TEXT PRIMARY KEY,
 size INTEGER NOT NULL,
 data BLOB NOT NULL
);
CREATE TABLE artifact_state (
 artifact TEXT PRIMARY KEY,
 state TEXT NOT NULL,
 updated_at INTEGER NOT NULL
);
CREATE TABLE artifact_uploads (
 hash TEXT PRIMARY KEY,
 at INTEGER NOT NULL
);
CREATE TABLE artifact_versions (
 artifact TEXT NOT NULL,
 version INTEGER NOT NULL,
 entry TEXT NOT NULL,
 manifest TEXT NOT NULL,
 bytes INTEGER NOT NULL,
 cell TEXT,
 created_at INTEGER NOT NULL,
 PRIMARY KEY (artifact, version)
);
CREATE TABLE artifacts (
 id TEXT PRIMARY KEY,
 key TEXT NOT NULL,
 session TEXT NOT NULL,
 workspace TEXT NOT NULL,
 title TEXT NOT NULL,
 version INTEGER NOT NULL,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL
);
CREATE TABLE ask_dropped (id INTEGER PRIMARY KEY);
CREATE TABLE ask_places (
  ask_session INTEGER NOT NULL,
  seq INTEGER NOT NULL,
  line INTEGER NOT NULL,
  vector_id INTEGER NOT NULL,
  PRIMARY KEY(ask_session, seq, line)
) WITHOUT ROWID;
CREATE TABLE ask_sessions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session TEXT NOT NULL UNIQUE REFERENCES sessions(id) ON DELETE CASCADE,
  profile TEXT NOT NULL,
  model TEXT NOT NULL,
  low INTEGER NOT NULL,
  high INTEGER NOT NULL
);
CREATE TABLE ask_vectors (
  id INTEGER PRIMARY KEY,
  hash BLOB NOT NULL UNIQUE,
  places INTEGER NOT NULL DEFAULT 0,
  vector BLOB NOT NULL
);
CREATE TABLE breaking_migrations (
  name TEXT PRIMARY KEY,
  recorded_at INTEGER NOT NULL
);
CREATE TABLE cell_host_media (
  receipt TEXT PRIMARY KEY NOT NULL,
  session TEXT NOT NULL,
  cell TEXT NOT NULL REFERENCES cells(id) ON DELETE CASCADE,
  payload BLOB NOT NULL,
  expires_at INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE cell_traces(id TEXT PRIMARY KEY REFERENCES cells(id),payload BLOB NOT NULL);
CREATE TABLE cells (
      id TEXT PRIMARY KEY, session TEXT NOT NULL, source TEXT NOT NULL,
      status TEXT NOT NULL CHECK(status IN ('saved','finished')),
      started INTEGER NOT NULL DEFAULT 0 CHECK(started IN (0,1)),
      parent TEXT REFERENCES cells(id),
      payload BLOB,
      created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')), start_call TEXT,
      CHECK((status='saved' AND payload IS NULL) OR (status='finished' AND payload IS NOT NULL))
    );
CREATE TABLE checklist_items (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session TEXT NOT NULL,
  text TEXT NOT NULL CHECK(length(trim(text)) > 0),
  done INTEGER NOT NULL DEFAULT 0 CHECK(done IN (0, 1)),
  completion_order INTEGER,
  reminded INTEGER NOT NULL DEFAULT 0 CHECK(reminded IN (0, 1)),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE compaction_notes(session TEXT PRIMARY KEY,users INTEGER NOT NULL CHECK(users >= 0),fingerprint TEXT NOT NULL,digest TEXT,text TEXT NOT NULL);
CREATE TABLE continuation_markers(operation_id TEXT NOT NULL,session TEXT NOT NULL REFERENCES sessions(id),seq INTEGER NOT NULL,payload BLOB NOT NULL, timestamp INTEGER, turn_id TEXT,UNIQUE(session,operation_id));
CREATE TABLE discord_allowed (
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL,
 name TEXT,
 added_at INTEGER NOT NULL,
 PRIMARY KEY(bot,user_id)
);
CREATE TABLE discord_bots (
 id TEXT PRIMARY KEY,
 session TEXT NOT NULL UNIQUE REFERENCES sessions(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 token TEXT NOT NULL,
 owner_id TEXT NOT NULL,
 enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
 application_id TEXT,
 user_id TEXT,
 username TEXT,
 revision INTEGER NOT NULL DEFAULT 1,
 created_at INTEGER
, token_ref TEXT);
CREATE TABLE discord_channel_refs (
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 channel_id TEXT NOT NULL,
 ref INTEGER NOT NULL,
 guild_name TEXT,
 channel_name TEXT,
 PRIMARY KEY(bot,channel_id),
 UNIQUE(bot,ref)
);
CREATE TABLE discord_channels (
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 channel_id TEXT NOT NULL,
 guild_id TEXT,
 guild_name TEXT,
 channel_name TEXT,
 delivery TEXT NOT NULL CHECK(delivery IN ('turn','tool')),
 mentions_only INTEGER NOT NULL DEFAULT 0 CHECK(mentions_only IN (0,1)),
 PRIMARY KEY(bot,channel_id)
);
CREATE TABLE discord_cursors (
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 channel_id TEXT NOT NULL,
 last_seen TEXT NOT NULL,
 PRIMARY KEY(bot,channel_id)
);
CREATE TABLE discord_instructors (
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL,
 name TEXT,
 added_at INTEGER NOT NULL,
 PRIMARY KEY(bot,user_id)
);
CREATE TABLE discord_memory_epochs (
  session TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  epoch TEXT NOT NULL
);
CREATE TABLE discord_memory_routes (
  session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  bot TEXT NOT NULL, bot_user TEXT NOT NULL, recall INTEGER NOT NULL,
  channel TEXT NOT NULL, message TEXT NOT NULL, author TEXT NOT NULL,
  parent TEXT, dm INTEGER NOT NULL, mentioned INTEGER NOT NULL, epoch TEXT NOT NULL,
  PRIMARY KEY(bot,channel,message)
);
CREATE TABLE discord_message_refs (
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 channel_id TEXT NOT NULL,
 number INTEGER NOT NULL,
 message_id TEXT NOT NULL,
 author_id TEXT,
 author_name TEXT,
 excerpt TEXT,
 deleted INTEGER NOT NULL DEFAULT 0 CHECK(deleted IN (0,1)),
 PRIMARY KEY(bot,channel_id,number),
 UNIQUE(bot,channel_id,message_id)
);
CREATE TABLE discord_question_cards (
 set_id TEXT PRIMARY KEY NOT NULL,
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 channel_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 draft TEXT NOT NULL DEFAULT '{}',
 open INTEGER NOT NULL DEFAULT 1 CHECK(open IN (0,1))
);
CREATE TABLE discord_requests (
 bot TEXT NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL,
 username TEXT NOT NULL,
 preview TEXT NOT NULL,
 last_at INTEGER NOT NULL,
 count INTEGER NOT NULL DEFAULT 1,
 PRIMARY KEY(bot,user_id)
);
CREATE TABLE export_findings (
 job TEXT NOT NULL REFERENCES export_jobs(id) ON DELETE CASCADE,
 line INTEGER NOT NULL,
 ord INTEGER NOT NULL,
 path TEXT NOT NULL,
 target TEXT NOT NULL CHECK(target IN ('value','key')),
 category TEXT NOT NULL,
 source TEXT NOT NULL CHECK(source IN ('model','rule','keep')),
 start INTEGER NOT NULL,
 stop INTEGER NOT NULL,
 PRIMARY KEY(job,line,ord)
) WITHOUT ROWID;
CREATE TABLE export_jobs (
 id TEXT PRIMARY KEY,
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 scope TEXT NOT NULL CHECK(scope IN ('session','turn')),
 state TEXT NOT NULL CHECK(state IN ('running','review','ready','failed','cancelled')),
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 first INTEGER NOT NULL,
 upper INTEGER NOT NULL,
 request_upper INTEGER NOT NULL,
 findings INTEGER NOT NULL DEFAULT 0,
 categories TEXT NOT NULL DEFAULT '[]',
 omissions TEXT NOT NULL DEFAULT '[]',
 archive_bytes INTEGER,
 archive_sha256 TEXT,
 rules_version TEXT,
 failure TEXT,
 disk_needed INTEGER,
 disk_free INTEGER,
 revision INTEGER NOT NULL DEFAULT 1,
 lines INTEGER NOT NULL DEFAULT 0,
 progress_done INTEGER NOT NULL DEFAULT 0,
 progress_total INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE extension_defaults (name TEXT PRIMARY KEY) WITHOUT ROWID;
CREATE TABLE family_remote (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 member TEXT NOT NULL,
 relation TEXT NOT NULL CHECK(relation IN ('parent','child','sibling')),
 name TEXT NOT NULL,
 peer TEXT NOT NULL,
 host TEXT NOT NULL,
 PRIMARY KEY(session,member)
) WITHOUT ROWID;
CREATE TABLE honcho_bindings (
  session TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  grant_token TEXT NOT NULL, endpoint TEXT NOT NULL, workspace TEXT NOT NULL,
  human TEXT NOT NULL, assistant TEXT NOT NULL, remote TEXT NOT NULL,
  cursor INTEGER NOT NULL, start_seq INTEGER NOT NULL, floor_seq INTEGER NOT NULL, backfill_cursor INTEGER NOT NULL DEFAULT -1,
  revision INTEGER NOT NULL DEFAULT 0, blocked TEXT NOT NULL DEFAULT '', last_delivery INTEGER NOT NULL DEFAULT 0,
  next_attempt INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE honcho_boundaries (
  session TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  floor_seq INTEGER NOT NULL, require_bind INTEGER NOT NULL
);
CREATE TABLE honcho_discord_jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  bot TEXT NOT NULL, epoch TEXT NOT NULL, channel TEXT NOT NULL, author TEXT NOT NULL, message TEXT NOT NULL,
  grant_token TEXT NOT NULL, target TEXT NOT NULL, content TEXT NOT NULL,
  recall INTEGER NOT NULL, created TEXT,
  attempted INTEGER NOT NULL DEFAULT 0,
  next_attempt INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0,
  UNIQUE(bot,channel,message)
);
CREATE TABLE honcho_fork_runs (
  session TEXT NOT NULL REFERENCES honcho_forks(session) ON DELETE CASCADE,
  first_seq INTEGER NOT NULL, last_seq INTEGER NOT NULL, delta INTEGER NOT NULL,
  PRIMARY KEY (session,first_seq)
);
CREATE TABLE honcho_forks (
  session TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  parent TEXT NOT NULL, parent_remote TEXT NOT NULL, parent_grant TEXT NOT NULL,
  parent_revision INTEGER NOT NULL, cutoff INTEGER NOT NULL, state TEXT NOT NULL DEFAULT 'available'
);
CREATE TABLE honcho_outbox (
  session TEXT NOT NULL REFERENCES honcho_bindings(session) ON DELETE CASCADE,
  seq INTEGER NOT NULL, part INTEGER NOT NULL, peer TEXT NOT NULL,
  source_key TEXT NOT NULL, content TEXT NOT NULL, created TEXT,
  attempted INTEGER NOT NULL DEFAULT 0,
  copy_remote TEXT NOT NULL DEFAULT '', copy_source TEXT NOT NULL DEFAULT '', copy_receipt TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(session,seq,part)
);
CREATE TABLE honcho_owner_epochs (
  session TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  epoch TEXT NOT NULL
);
CREATE TABLE honcho_receipts (
  session TEXT NOT NULL REFERENCES honcho_bindings(session) ON DELETE CASCADE,
  seq INTEGER NOT NULL, part INTEGER NOT NULL, source_key TEXT NOT NULL, receipt TEXT NOT NULL,
  PRIMARY KEY (session,seq,part)
);
CREATE TABLE image_copies(source TEXT NOT NULL REFERENCES images(hash) ON DELETE CASCADE,profile TEXT NOT NULL,mime_type TEXT,hash TEXT,data BLOB,failure TEXT,retry_at INTEGER, width INTEGER NOT NULL DEFAULT 0, height INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(source,profile));
CREATE TABLE image_thumbnails(hash TEXT NOT NULL REFERENCES images(hash) ON DELETE CASCADE,edge INTEGER NOT NULL,mime_type TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(hash,edge));
CREATE TABLE images(hash TEXT PRIMARY KEY,data BLOB NOT NULL);
CREATE TABLE input_turns(id TEXT PRIMARY KEY,session TEXT NOT NULL,state TEXT NOT NULL CHECK(state IN ('running','completed','interrupted','failed','abandoned')),started_at INTEGER NOT NULL,ended_at INTEGER,outcome_code TEXT,outcome_detail TEXT);
CREATE TABLE kernel_calls (
      kernel TEXT NOT NULL, call TEXT NOT NULL, reply_seq INTEGER,
      PRIMARY KEY (kernel, call));
CREATE TABLE kernel_links (
      session TEXT PRIMARY KEY, kernel TEXT NOT NULL UNIQUE, token TEXT NOT NULL,
      run_dir TEXT NOT NULL, cwd TEXT NOT NULL, modules TEXT NOT NULL,
      pid INTEGER, pgid INTEGER, leader TEXT, epoch INTEGER NOT NULL DEFAULT 0,
      out_seq INTEGER NOT NULL DEFAULT 0, groups TEXT NOT NULL DEFAULT '{}',
      created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')), home TEXT);
CREATE TABLE kernel_lost (
      session TEXT PRIMARY KEY, jobs TEXT NOT NULL);
CREATE TABLE kernel_orphans (
      kernel TEXT PRIMARY KEY, session TEXT NOT NULL, run_dir TEXT NOT NULL,
      cwd TEXT NOT NULL, pid INTEGER, pgid INTEGER, leader TEXT,
      groups TEXT NOT NULL DEFAULT '{}', home TEXT, orphaned_at INTEGER NOT NULL,
      announced INTEGER NOT NULL DEFAULT 0);
CREATE TABLE kernel_outbox (
      session TEXT NOT NULL, kernel TEXT NOT NULL, seq INTEGER NOT NULL,
      frame BLOB NOT NULL, PRIMARY KEY (session, kernel, seq));
CREATE TABLE kernel_stages (
      session TEXT PRIMARY KEY, kernel TEXT NOT NULL UNIQUE, token TEXT NOT NULL,
      run_dir TEXT NOT NULL, cwd TEXT NOT NULL, modules TEXT NOT NULL,
      pid INTEGER, pgid INTEGER, leader TEXT, epoch INTEGER NOT NULL DEFAULT 0,
      out_seq INTEGER NOT NULL DEFAULT 0, groups TEXT NOT NULL DEFAULT '{}',
      ready INTEGER NOT NULL DEFAULT 0, home TEXT);
CREATE TABLE lcm_compaction_edge(child INTEGER PRIMARY KEY REFERENCES lcm_compaction_node(id),parent INTEGER NOT NULL REFERENCES lcm_compaction_node(id),position INTEGER NOT NULL CHECK(position >= 0));
CREATE TABLE lcm_compaction_node(id INTEGER PRIMARY KEY AUTOINCREMENT,session TEXT NOT NULL REFERENCES sessions(id),depth INTEGER NOT NULL CHECK(depth >= 0),first_seq INTEGER NOT NULL,last_seq INTEGER NOT NULL,summary TEXT NOT NULL, voice TEXT NOT NULL DEFAULT 'spec', cut_off INTEGER NOT NULL DEFAULT 0, written_by INTEGER);
CREATE TABLE lcm_compaction_state(session TEXT PRIMARY KEY REFERENCES sessions(id),last_seq INTEGER NOT NULL CHECK(last_seq >= 0));
CREATE TABLE lcm_pending_memory(id INTEGER PRIMARY KEY AUTOINCREMENT,session TEXT NOT NULL REFERENCES sessions(id),first_seq INTEGER NOT NULL,last_seq INTEGER NOT NULL CHECK(last_seq >= first_seq),summary TEXT NOT NULL, cut_off INTEGER NOT NULL DEFAULT 0, written_by INTEGER);
CREATE TABLE link_migration_conflicts (workspace TEXT PRIMARY KEY, origin TEXT NOT NULL);
CREATE TABLE link_revision_clock (id INTEGER PRIMARY KEY CHECK(id=1), value INTEGER NOT NULL);
CREATE TABLE link_revisions (workspace TEXT PRIMARY KEY, revision INTEGER NOT NULL);
CREATE TABLE mail (
 id TEXT PRIMARY KEY,
 recipient TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 sender TEXT REFERENCES sessions(id) ON DELETE SET NULL,
 sender_name TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('task','request','message','result','unreviewed','webhook','event','chat','continue','acp','shell','note','job')),
 body TEXT NOT NULL,
 created_at INTEGER NOT NULL,
 delivered_at INTEGER,
 delivery_owner TEXT NOT NULL DEFAULT 'mail' CHECK(delivery_owner IN ('mail','input')),
 attempts INTEGER NOT NULL DEFAULT 0,
 last_error TEXT,
 position INTEGER NOT NULL DEFAULT 0,
 display TEXT,
 payload BLOB,
 dropped_at INTEGER,
 deliver TEXT NOT NULL DEFAULT 'steer' CHECK(deliver IN ('steer','wait','alone','next_turn','attach')),
 key TEXT
, held_until INTEGER);
CREATE TABLE mail_outbox (
 id TEXT PRIMARY KEY,
 recipient TEXT NOT NULL,
 sender TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 sender_name TEXT NOT NULL,
 kind TEXT NOT NULL,
 body TEXT NOT NULL,
 created_at INTEGER NOT NULL,
 peer TEXT NOT NULL,
 host TEXT NOT NULL,
 direction TEXT NOT NULL CHECK(direction IN ('push','pull')),
 delivered_at INTEGER,
 bounced_at INTEGER,
 last_error TEXT
) WITHOUT ROWID;
CREATE TABLE mail_peers (
 peer TEXT PRIMARY KEY,
 host TEXT NOT NULL,
 unreachable_since INTEGER,
 last_error TEXT,
 collected_at INTEGER
) WITHOUT ROWID;
CREATE TABLE mail_remote (
 letter TEXT PRIMARY KEY REFERENCES mail(id) ON DELETE CASCADE,
 sender TEXT NOT NULL,
 peer TEXT NOT NULL,
 host TEXT NOT NULL
) WITHOUT ROWID;
CREATE TABLE mail_stops (
 letter TEXT PRIMARY KEY REFERENCES mail(id) ON DELETE CASCADE,
 reason TEXT NOT NULL,
 detail TEXT
) WITHOUT ROWID;
CREATE TABLE mcp_catalogues(server TEXT PRIMARY KEY,fingerprint TEXT NOT NULL,catalogue BLOB NOT NULL);
CREATE TABLE mcp_channel_subscriptions (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 status TEXT NOT NULL DEFAULT 'connecting' CHECK(status IN ('connecting','listening','unavailable')),
 detail TEXT,
 created_at INTEGER NOT NULL,
 PRIMARY KEY(session, server)
) WITHOUT ROWID;
CREATE TABLE mcp_editor_channel_subscriptions (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 status TEXT NOT NULL DEFAULT 'connecting' CHECK(status IN ('connecting','listening','unavailable')),
 detail TEXT,
 created_at INTEGER NOT NULL,
 PRIMARY KEY(session, server)
) WITHOUT ROWID;
CREATE TABLE mcp_editor_event_subscriptions (
 id TEXT PRIMARY KEY,
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 fingerprint TEXT NOT NULL,
 name TEXT NOT NULL,
 arguments TEXT NOT NULL,
 cursor TEXT,
 max_age_ms INTEGER,
 next_at INTEGER NOT NULL,
 failures INTEGER NOT NULL DEFAULT 0 CHECK(failures >= 0),
 status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','paused')),
 detail TEXT,
 truncated INTEGER NOT NULL DEFAULT 0 CHECK(truncated IN (0,1)),
 seen TEXT NOT NULL DEFAULT '[]',
 seen_bytes INTEGER NOT NULL DEFAULT 2 CHECK(seen_bytes >= 0),
 created_at INTEGER NOT NULL,
 filtered INTEGER NOT NULL DEFAULT 0 CHECK(filtered IN (0,1)),
 filter TEXT,
 pending TEXT
);
CREATE TABLE mcp_editor_resource_subscriptions (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 uri TEXT NOT NULL,
 status TEXT NOT NULL DEFAULT 'connecting' CHECK(status IN ('connecting','listening','unavailable')),
 detail TEXT,
 created_at INTEGER NOT NULL,
 PRIMARY KEY(session, server, uri)
) WITHOUT ROWID;
CREATE TABLE mcp_event_subscriptions (
 id TEXT PRIMARY KEY,
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 fingerprint TEXT NOT NULL,
 name TEXT NOT NULL,
 arguments TEXT NOT NULL,
 cursor TEXT,
 max_age_ms INTEGER,
 next_at INTEGER NOT NULL,
 failures INTEGER NOT NULL DEFAULT 0 CHECK(failures >= 0),
 status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','paused')),
 detail TEXT,
 truncated INTEGER NOT NULL DEFAULT 0 CHECK(truncated IN (0,1)),
 seen TEXT NOT NULL DEFAULT '[]',
 seen_bytes INTEGER NOT NULL DEFAULT 2 CHECK(seen_bytes >= 0),
 created_at INTEGER NOT NULL,
 filtered INTEGER NOT NULL DEFAULT 0 CHECK(filtered IN (0,1)),
 filter TEXT,
 pending TEXT
);
CREATE TABLE mcp_loads (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 loaded INTEGER NOT NULL,
 first_at INTEGER NOT NULL,
 last_at INTEGER NOT NULL,
 PRIMARY KEY(session, server)
) WITHOUT ROWID;
CREATE TABLE mcp_resource_subscriptions (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 uri TEXT NOT NULL,
 status TEXT NOT NULL DEFAULT 'connecting' CHECK(status IN ('connecting','listening','unavailable')),
 detail TEXT,
 created_at INTEGER NOT NULL,
 PRIMARY KEY(session, server, uri)
) WITHOUT ROWID;
CREATE TABLE migrations(name TEXT PRIMARY KEY,applied_at INTEGER NOT NULL);
CREATE TABLE move_occurrences(move TEXT NOT NULL,kind TEXT NOT NULL,origin TEXT NOT NULL,key TEXT NOT NULL,PRIMARY KEY(move,kind,origin,key)) WITHOUT ROWID;
CREATE TABLE moves(id TEXT PRIMARY KEY,session TEXT NOT NULL,target TEXT NOT NULL,state TEXT NOT NULL CHECK(state IN ('checking','exporting','copying','activating','checklist','active','failed')),reason TEXT,error_code TEXT,error_detail TEXT,bytes_done INTEGER NOT NULL DEFAULT 0,bytes_total INTEGER NOT NULL DEFAULT 0,target_session TEXT,target_home TEXT,lost TEXT NOT NULL DEFAULT '[]',created_at INTEGER NOT NULL,updated_at INTEGER NOT NULL, sessions TEXT NOT NULL DEFAULT '[]', since INTEGER, bindings TEXT NOT NULL DEFAULT '[]', profiles TEXT NOT NULL DEFAULT '{}');
CREATE TABLE operations(id TEXT PRIMARY KEY,fingerprint TEXT NOT NULL,kind TEXT NOT NULL,target TEXT NOT NULL,status TEXT NOT NULL CHECK(status IN ('accepted','rejected')),http_status INTEGER NOT NULL,response TEXT NOT NULL,created_at INTEGER NOT NULL,terminal_at INTEGER,delivery TEXT CHECK(delivery IN ('pending','committed','cancelled')),blocking_reason TEXT,committed_seq INTEGER, acceptance_order INTEGER, turn_id TEXT, client_id TEXT, rejection_code TEXT, rejection_detail TEXT);
CREATE TABLE paperclips (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 topic TEXT NOT NULL CHECK(topic IN ('harness','workflow','bug','user','other')),
 title TEXT NOT NULL DEFAULT '',
 message TEXT NOT NULL CHECK(length(trim(message)) > 0),
 suggestion TEXT NOT NULL DEFAULT '',
 reply TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 resolved_by TEXT,
 status TEXT NOT NULL DEFAULT 'open' CHECK(status IN ('open','acknowledged','resolved','dismissed')),
 session TEXT,
 cwd TEXT NOT NULL,
 created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
 revision INTEGER NOT NULL DEFAULT 1,
 updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE pending_inputs(seq INTEGER PRIMARY KEY AUTOINCREMENT,operation_id TEXT NOT NULL UNIQUE REFERENCES operations(id),session TEXT NOT NULL REFERENCES sessions(id),payload BLOB NOT NULL,accepted_at INTEGER NOT NULL);
CREATE TABLE persistent_agent_failed_merge(session TEXT NOT NULL, nodes TEXT NOT NULL, failed_ms INTEGER NOT NULL, PRIMARY KEY(session, nodes));
CREATE TABLE persona_definitions (
  workspace TEXT NOT NULL,
  id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  definition TEXT NOT NULL,
  metadata TEXT NOT NULL,
  PRIMARY KEY(workspace, id, revision)
);
CREATE TABLE persona_file_baselines (
  workspace TEXT NOT NULL,
  id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  source TEXT NOT NULL,
  PRIMARY KEY(workspace,id)
);
CREATE TABLE persona_heads (
  workspace TEXT NOT NULL,
  id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  archived INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(workspace, id)
);
CREATE TABLE photon_checkpoints (
      session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      server TEXT NOT NULL, recipient TEXT NOT NULL, sequence INTEGER NOT NULL,
      PRIMARY KEY (session, server, recipient));
CREATE TABLE photon_messages (
      session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      server TEXT NOT NULL, recipient TEXT NOT NULL, guid TEXT NOT NULL,
      PRIMARY KEY (session, server, recipient, guid));
CREATE TABLE photon_outbox (
      session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      server TEXT NOT NULL, recipient TEXT NOT NULL, guid TEXT NOT NULL,
      text TEXT NOT NULL,
      PRIMARY KEY (session, server, recipient, guid));
CREATE TABLE photon_pairing (
      id INTEGER PRIMARY KEY CHECK (id = 1),
      generation INTEGER NOT NULL,
      session TEXT, server TEXT, recipient TEXT);
CREATE TABLE photon_pending_reads (
      session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      server TEXT NOT NULL, recipient TEXT NOT NULL, letter_id TEXT NOT NULL,
      PRIMARY KEY (session, server, recipient));
CREATE TABLE photon_reactions (
      session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      server TEXT NOT NULL, recipient TEXT NOT NULL, guid TEXT NOT NULL,
      attempted_at INTEGER NOT NULL,
      PRIMARY KEY (session, server, recipient, guid));
CREATE TABLE photon_replies (
      session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      server TEXT NOT NULL, recipient TEXT NOT NULL, guid TEXT NOT NULL,
      kind TEXT NOT NULL DEFAULT 'text', text TEXT NOT NULL, sent_guid TEXT,
      PRIMARY KEY (session, server, recipient, guid));
CREATE TABLE photon_sends (
      session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      server TEXT NOT NULL, recipient TEXT NOT NULL, send_key TEXT NOT NULL,
      client_id TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'text',
      text TEXT NOT NULL, sent_guid TEXT,
      PRIMARY KEY (session, server, recipient, send_key));
CREATE TABLE provider_requests(id INTEGER PRIMARY KEY AUTOINCREMENT,session TEXT NOT NULL REFERENCES sessions(id),seq INTEGER,kind TEXT NOT NULL,profile TEXT NOT NULL,provider TEXT NOT NULL,account TEXT,model TEXT NOT NULL,started_ms INTEGER NOT NULL,finished_ms INTEGER NOT NULL,outcome TEXT NOT NULL,status INTEGER,error TEXT,input_tokens INTEGER,cached_input_tokens INTEGER,cache_creation_tokens INTEGER,cache_write_5m_tokens INTEGER,cache_write_1h_tokens INTEGER,output_tokens INTEGER,reasoning_tokens INTEGER,head_hash TEXT NOT NULL,inputs INTEGER NOT NULL,replaced INTEGER,projection_hash TEXT,strategy TEXT,cache_marks TEXT NOT NULL DEFAULT '[]',cost TEXT, run_id TEXT, input_chain TEXT, first_event_ms INTEGER, streamed_events INTEGER, streamed_thinking_bytes INTEGER, streamed_output_bytes INTEGER, first_byte_ms INTEGER, total_tokens INTEGER, response_id TEXT, model_version TEXT, trace_id TEXT, effort TEXT, max_output_tokens INTEGER, output_room INTEGER, thread TEXT, thread_inputs INTEGER, thread_hash TEXT);
CREATE TABLE proxy_files (
  id TEXT PRIMARY KEY NOT NULL,
  profile TEXT NOT NULL,
  filename TEXT NOT NULL,
  mime_type TEXT NOT NULL,
  bytes INTEGER NOT NULL,
  width INTEGER NOT NULL,
  height INTEGER NOT NULL,
  created INTEGER NOT NULL,
  last_used INTEGER NOT NULL
);
CREATE TABLE proxy_responses (
  id TEXT PRIMARY KEY NOT NULL,
  previous TEXT,
  profile TEXT NOT NULL,
  system TEXT,
  fingerprint TEXT NOT NULL,
  thread TEXT,
  input BLOB NOT NULL,
  output BLOB NOT NULL,
  last_used INTEGER NOT NULL
);
CREATE TABLE proxy_turns (
  token TEXT PRIMARY KEY NOT NULL,
  state BLOB NOT NULL,
  last_used INTEGER NOT NULL
);
CREATE TABLE question_sets (
  id TEXT PRIMARY KEY NOT NULL,
  session TEXT NOT NULL,
  asker_name TEXT NOT NULL DEFAULT '',
  target_session TEXT,
  target_name TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  blocking INTEGER NOT NULL DEFAULT 1 CHECK(blocking IN (0, 1)),
  status TEXT NOT NULL DEFAULT 'open' CHECK(status IN ('open', 'answered', 'dismissed', 'withdrawn')),
  questions_json TEXT NOT NULL,
  answers_json TEXT,
  reason TEXT NOT NULL DEFAULT '',
  revision INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  settled_at INTEGER,
  settled_via TEXT NOT NULL DEFAULT ''
);
CREATE TABLE quota_sample (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 account TEXT NOT NULL,
 provider TEXT NOT NULL,
 plan TEXT,
 limit_id TEXT NOT NULL DEFAULT '',
 label TEXT NOT NULL DEFAULT '',
 used_percent REAL,
 window_label TEXT,
 window_seconds INTEGER,
 resets_at INTEGER,
 scope TEXT,
 status TEXT NOT NULL DEFAULT '',
 error TEXT,
 observed_at INTEGER NOT NULL,
 source TEXT NOT NULL DEFAULT 'poll'
);
CREATE TABLE rolling_compaction_state(session TEXT PRIMARY KEY,summary TEXT NOT NULL,cutoff_count INTEGER NOT NULL CHECK(cutoff_count >= 0),source_hash TEXT NOT NULL);
CREATE TABLE schedules (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('recurring','heartbeat','once')),
 prompt TEXT NOT NULL,
 next_at INTEGER NOT NULL,
 every_seconds INTEGER,
 revision INTEGER NOT NULL DEFAULT 1,
 created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
 updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE session_creation(session_id TEXT PRIMARY KEY,submitted TEXT,resolved TEXT,decided_at INTEGER,deleted_at INTEGER);
CREATE TABLE session_effective_extension_grants (
  session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  token TEXT NOT NULL,
  default_enabled INTEGER NOT NULL CHECK(default_enabled IN (0,1)),
  PRIMARY KEY (session,name)
);
CREATE TABLE session_extension_grants (
  session TEXT NOT NULL,
  name TEXT NOT NULL,
  token TEXT NOT NULL,
  PRIMARY KEY (session, name),
  FOREIGN KEY (session, name) REFERENCES session_extensions(session, name)
    ON DELETE CASCADE ON UPDATE CASCADE
);
CREATE TABLE session_extensions (
  session TEXT NOT NULL,
  name TEXT NOT NULL,
  enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
  PRIMARY KEY(session,name)
);
CREATE TABLE session_family (
 session TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 parent TEXT NOT NULL REFERENCES sessions(id),
 name TEXT NOT NULL,
 depth INTEGER NOT NULL CHECK(depth >= 1),
 created_at INTEGER NOT NULL,
 closed_at INTEGER, verifier TEXT NOT NULL DEFAULT '',
 UNIQUE(parent,name)
);
CREATE TABLE session_hooks (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 event TEXT NOT NULL,
 matcher TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL,
 PRIMARY KEY(session, name)
) WITHOUT ROWID;
CREATE TABLE session_personas(
  session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq INTEGER NOT NULL,
  snapshot TEXT,
  metadata TEXT,
  PRIMARY KEY(session,seq)
);
CREATE TABLE session_preferences_import(version INTEGER PRIMARY KEY CHECK(version=1));
CREATE TABLE session_profile_renames(session TEXT NOT NULL REFERENCES sessions(id),from_name TEXT NOT NULL,to_name TEXT NOT NULL,through_seq INTEGER NOT NULL);
CREATE TABLE session_profiles(session TEXT NOT NULL REFERENCES sessions(id),provider TEXT NOT NULL,PRIMARY KEY(session,provider)) WITHOUT ROWID;
CREATE TABLE session_prompts(session TEXT NOT NULL REFERENCES sessions(id),kind TEXT NOT NULL CHECK(kind IN ('known','pinned')),instructions TEXT NOT NULL,context BLOB NOT NULL,tools TEXT,head INTEGER,PRIMARY KEY(session,kind));
CREATE TABLE session_selection(session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,kind TEXT NOT NULL,candidate TEXT NOT NULL,preference_key TEXT NOT NULL,enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),PRIMARY KEY(session,kind,candidate));
CREATE TABLE session_side_questions(session TEXT PRIMARY KEY REFERENCES sessions(id),id TEXT NOT NULL,question TEXT NOT NULL,asked_at INTEGER NOT NULL,dismissed INTEGER NOT NULL DEFAULT 0 CHECK(dismissed IN (0,1)),status TEXT NOT NULL CHECK(status IN ('running','answered','failed','cancelled')),answer TEXT,checkpoint INTEGER,failure TEXT,continuation_status TEXT CHECK(continuation_status IN ('none','continuing','continued')),continuation_session TEXT);
CREATE TABLE session_visits(id TEXT PRIMARY KEY,session_id TEXT NOT NULL,opens INTEGER NOT NULL,created_at INTEGER NOT NULL);
CREATE TABLE sessions(id TEXT PRIMARY KEY,title TEXT NOT NULL DEFAULT 'new session',cwd TEXT NOT NULL,model TEXT NOT NULL,protocol TEXT NOT NULL,stage TEXT NOT NULL DEFAULT 'idle',provider TEXT,fast INTEGER NOT NULL DEFAULT 0 CHECK(fast IN (0,1)),activity_seq INTEGER,last_assistant_at INTEGER,usage_model TEXT,usage_recorded_at INTEGER,usage_prompt_tokens INTEGER,usage_completion_tokens INTEGER,usage_cached_prompt_tokens INTEGER,usage_cache_creation_tokens INTEGER,effort TEXT, usage_cache_write_5m_tokens INTEGER, usage_cache_write_1h_tokens INTEGER, usage_reasoning_tokens INTEGER, usage_cache TEXT, usage_cache_miss_tokens INTEGER, usage_cache_drift_tokens INTEGER, usage_spent TEXT, prepared_head INTEGER, prompt_warm_until INTEGER, name TEXT, input_order INTEGER NOT NULL DEFAULT 0, created_at INTEGER, activity_at INTEGER, config_revision INTEGER NOT NULL DEFAULT 0, family_revision INTEGER NOT NULL DEFAULT 0, deletion_id TEXT, context_window INTEGER, role TEXT NOT NULL DEFAULT '', started_by TEXT, peer_closed_at INTEGER, persona_snapshot TEXT, persona_metadata TEXT, pending_switch_caller TEXT, pending_switch_provider TEXT, pending_switch_model TEXT, pending_switch_tier TEXT, pending_switch_tier_caller TEXT, pending_switch_effort TEXT, pending_switch_effort_caller TEXT, pinned INTEGER NOT NULL DEFAULT 0 CHECK(pinned IN (0,1)), pin_order INTEGER, archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1)), opens INTEGER NOT NULL DEFAULT 0 CHECK(opens >= 0), cyber_access TEXT CHECK(cyber_access IS NULL OR cyber_access = 'daybreak_blue'), live_output TEXT CHECK(live_output IS NULL OR live_output IN ('stream','capped','off')), tier TEXT, desired_workspace TEXT, workspace_revision INTEGER NOT NULL DEFAULT 0, workspace_move_id TEXT, preview_text TEXT NOT NULL DEFAULT '', preview_truncated INTEGER NOT NULL DEFAULT 0, preview_position INTEGER NOT NULL DEFAULT 0, transcript_count INTEGER, title_by_model INTEGER NOT NULL DEFAULT 0, auto_title_attempted INTEGER NOT NULL DEFAULT 0, acp INTEGER NOT NULL DEFAULT 0, acp_overlay_identities TEXT NOT NULL DEFAULT '[]', moved TEXT);
CREATE TABLE shell_command_output(session TEXT NOT NULL,id TEXT NOT NULL,offset INTEGER NOT NULL,content BLOB NOT NULL,PRIMARY KEY(session,id,offset),FOREIGN KEY(session,id) REFERENCES shell_commands(session,id) ON DELETE CASCADE);
CREATE TABLE shell_commands(session TEXT NOT NULL REFERENCES sessions(id),id TEXT NOT NULL,command TEXT NOT NULL,status TEXT NOT NULL,exit_code INTEGER,output TEXT NOT NULL DEFAULT '',output_bytes INTEGER NOT NULL DEFAULT 0,truncated INTEGER NOT NULL DEFAULT 0,error TEXT,history_seq INTEGER,delivery TEXT NOT NULL DEFAULT 'unknown',PRIMARY KEY(session,id));
CREATE TABLE skill_loads (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 scope TEXT NOT NULL,
 source TEXT NOT NULL,
 count INTEGER NOT NULL DEFAULT 1,
 first_at INTEGER NOT NULL,
 last_at INTEGER NOT NULL,
 PRIMARY KEY(session, name)
) WITHOUT ROWID;
CREATE TABLE snapcompact_archive(session TEXT PRIMARY KEY,users INTEGER NOT NULL CHECK(users >= 0),fingerprint TEXT NOT NULL,text TEXT NOT NULL,dropped INTEGER NOT NULL CHECK(dropped >= 0));
CREATE TABLE snapcompact_frames(key TEXT PRIMARY KEY,hash TEXT NOT NULL,data TEXT NOT NULL,width INTEGER NOT NULL,height INTEGER NOT NULL,bytes INTEGER NOT NULL,created_at INTEGER NOT NULL);
CREATE TABLE stats_backfill(source TEXT PRIMARY KEY,counted_through INTEGER NOT NULL,watermark INTEGER NOT NULL,done INTEGER NOT NULL,total INTEGER NOT NULL);
CREATE TABLE stats_hours(hour_ms INTEGER NOT NULL,kind TEXT NOT NULL,name TEXT NOT NULL,count INTEGER NOT NULL,PRIMARY KEY(hour_ms,kind,name)) WITHOUT ROWID;
CREATE TABLE submission_events(session TEXT NOT NULL REFERENCES sessions(id),seq INTEGER NOT NULL,operation_id TEXT NOT NULL,payload BLOB NOT NULL,UNIQUE(session,operation_id));
CREATE TABLE transcript(seq INTEGER PRIMARY KEY AUTOINCREMENT,session TEXT NOT NULL REFERENCES sessions(id),payload BLOB NOT NULL,timestamp INTEGER,provider TEXT,thought_ms INTEGER,row_class TEXT CHECK(row_class IN ('user','image_fit','other')), phase TEXT CHECK(phase IN ('commentary','final')), turn_id TEXT, calls_indexed INTEGER NOT NULL DEFAULT 0 CHECK(calls_indexed IN (0,1)), stamped INTEGER NOT NULL DEFAULT 0 CHECK(stamped IN (0,1)), row_kind TEXT, summary_indexed INTEGER NOT NULL DEFAULT 0, progress_call_id TEXT, tool_title TEXT, tool_failed INTEGER, produced_by INTEGER, first_sent_by INTEGER);
CREATE TABLE transcript_calls(session TEXT NOT NULL REFERENCES sessions(id),call_id TEXT NOT NULL,seq INTEGER NOT NULL REFERENCES transcript(seq),name TEXT NOT NULL,call_index INTEGER NOT NULL,arguments_bytes INTEGER NOT NULL,PRIMARY KEY(session,call_id,seq));
CREATE TABLE transcript_links(since INTEGER NOT NULL);
CREATE TABLE transcript_quarantine(seq INTEGER PRIMARY KEY,session TEXT NOT NULL REFERENCES sessions(id),payload BLOB NOT NULL,healed_at INTEGER NOT NULL);
CREATE TABLE transcript_rewrites(id INTEGER PRIMARY KEY AUTOINCREMENT, session TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE VIRTUAL TABLE transcript_text USING fts5(text,tokenize='trigram',detail='none',content='',contentless_delete=1);
CREATE TABLE transcript_text_pending(seq INTEGER PRIMARY KEY);
CREATE TABLE transcript_traces(session TEXT NOT NULL REFERENCES sessions(id),cell_id TEXT NOT NULL,payload TEXT NOT NULL,PRIMARY KEY(session,cell_id));
CREATE TABLE transfer_occurrences(kind TEXT NOT NULL CHECK(kind IN ('schedule','webhook','letter')),origin TEXT NOT NULL,key TEXT NOT NULL,transfer TEXT NOT NULL,detail TEXT,PRIMARY KEY(kind,origin,key)) WITHOUT ROWID;
CREATE TABLE transfers(id TEXT NOT NULL,role TEXT NOT NULL CHECK(role IN ('export','import')),intent TEXT NOT NULL,state TEXT NOT NULL,manifest TEXT NOT NULL,bytes INTEGER NOT NULL,created_at INTEGER NOT NULL,updated_at INTEGER NOT NULL, workspace TEXT, activation TEXT,PRIMARY KEY(id,role));
CREATE TABLE usage_hours(hour_ms INTEGER NOT NULL,profile TEXT NOT NULL,provider TEXT NOT NULL,account TEXT NOT NULL,model TEXT NOT NULL,kind TEXT NOT NULL,calls INTEGER NOT NULL,errors INTEGER NOT NULL,input_tokens INTEGER NOT NULL,cached_input_tokens INTEGER NOT NULL,cache_creation_tokens INTEGER NOT NULL,output_tokens INTEGER NOT NULL,reasoning_tokens INTEGER NOT NULL,PRIMARY KEY(hour_ms,profile,provider,account,model,kind)) WITHOUT ROWID;
CREATE TABLE webhook_deliveries (
 id TEXT PRIMARY KEY,
 hook TEXT NOT NULL,
 name TEXT NOT NULL,
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 body BLOB NOT NULL,
 body_sha256 TEXT NOT NULL,
 event_key TEXT,
 received_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
 delivered_at TEXT,
 attempts INTEGER NOT NULL DEFAULT 0,
 last_error TEXT
);
CREATE TABLE webhook_hooks (
 id TEXT PRIMARY KEY,
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 secret TEXT NOT NULL,
 enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
 signature_header TEXT NOT NULL DEFAULT 'x-albedo-signature',
 signature_prefix TEXT NOT NULL DEFAULT 'sha256=',
 revision INTEGER NOT NULL DEFAULT 1, moved_to TEXT, moved_noted INTEGER NOT NULL DEFAULT 0, secret_ref TEXT,
 UNIQUE(session,name)
);
CREATE TABLE webhook_permissions (
 session TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 agent_manage INTEGER NOT NULL DEFAULT 0 CHECK(agent_manage IN (0,1)),
 revision INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE webhook_upgrades (
 name TEXT PRIMARY KEY,
 done_at INTEGER NOT NULL
);
CREATE TABLE work (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 title TEXT NOT NULL CHECK(length(trim(title)) > 0),
 notes TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'open' CHECK(status IN ('open','active','blocked','done','cancelled')),
 parent INTEGER REFERENCES work(id),
 session TEXT,
 run TEXT CHECK(run IS NULL OR session IS NOT NULL),
 cwd TEXT NOT NULL DEFAULT '__albedo_legacy__',
 revision INTEGER NOT NULL DEFAULT 1,
 created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
 updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE workspace_links (
  workspace TEXT PRIMARY KEY,
  grp INTEGER NOT NULL,
  linked_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE worktrees (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    path TEXT NOT NULL,
    workspace TEXT NOT NULL,
    repo TEXT NOT NULL,
    origin TEXT NOT NULL,
    kind TEXT NOT NULL,
    revision TEXT,
    branch TEXT,
    session TEXT,
    created_by TEXT,
    created_at INTEGER NOT NULL
  ) WITHOUT ROWID;
CREATE TABLE wrapped_seen(year INTEGER PRIMARY KEY,seen_at INTEGER NOT NULL);
CREATE TABLE wrapped_snapshots(year INTEGER PRIMARY KEY,utc_offset_minutes INTEGER NOT NULL DEFAULT 0,computed_at INTEGER,report TEXT,kaomoji TEXT,job_offset INTEGER,job_started_at INTEGER,failed_at INTEGER,failure TEXT, job_done INTEGER, job_total INTEGER);
CREATE VIEW kernel_records AS
      SELECT session,kernel,token,run_dir,cwd,modules,pid,pgid,leader,epoch,out_seq,groups FROM kernel_links
      UNION ALL
      SELECT session,kernel,token,run_dir,cwd,modules,pid,pgid,leader,epoch,out_seq,groups FROM kernel_stages;
CREATE VIEW unused_acp_candidates AS
SELECT id, created_at FROM sessions
WHERE acp=1 AND input_order=0
  AND NOT EXISTS (SELECT 1 FROM transcript WHERE session=sessions.id)
  AND deletion_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM session_family WHERE parent=sessions.id);
CREATE INDEX artifact_errors_by_artifact ON artifact_errors(artifact, id);
CREATE INDEX artifacts_by_change ON artifacts(updated_at DESC, id DESC);
CREATE INDEX artifacts_by_session ON artifacts(session, updated_at DESC);
CREATE INDEX cell_host_media_cell ON cell_host_media(cell);
CREATE INDEX cell_host_media_expiry ON cell_host_media(expires_at);
CREATE INDEX cell_host_media_session ON cell_host_media(session);
CREATE INDEX cells_images ON cells(session) WHERE payload IS NOT NULL AND instr(payload,CAST('stored_data' AS BLOB))>0;
CREATE INDEX cells_parent ON cells(parent) WHERE parent IS NOT NULL;
CREATE INDEX cells_session ON cells(session);
CREATE INDEX cells_unfinished ON cells(session) WHERE status='saved' AND started=1;
CREATE INDEX checklist_items_session
  ON checklist_items(session, done, id);
CREATE INDEX continuation_markers_session ON continuation_markers(session,seq);
CREATE INDEX discord_memory_recalled ON discord_memory_routes(channel,message,bot_user) WHERE recall=1;
CREATE INDEX discord_memory_routes_session ON discord_memory_routes(session);
CREATE INDEX discord_question_cards_bot ON discord_question_cards(bot, open);
CREATE INDEX effective_extension_default ON session_effective_extension_grants(name,default_enabled);
CREATE INDEX export_jobs_session ON export_jobs(session,created_at);
CREATE INDEX honcho_discord_due ON honcho_discord_jobs(session,next_attempt,id);
CREATE INDEX honcho_discord_pending ON honcho_discord_jobs(session,id);
CREATE INDEX honcho_due ON honcho_bindings(next_attempt);
CREATE INDEX images_text_data ON images(hash) WHERE typeof(data)='text';
CREATE INDEX input_turns_expiry ON input_turns(ended_at) WHERE ended_at IS NOT NULL;
CREATE INDEX input_turns_session ON input_turns(session);
CREATE INDEX kernel_calls_reply
      ON kernel_calls (kernel, reply_seq) WHERE reply_seq IS NOT NULL;
CREATE INDEX lcm_compaction_edge_parent ON lcm_compaction_edge(parent,position);
CREATE INDEX lcm_compaction_node_session ON lcm_compaction_node(session,first_seq);
CREATE INDEX lcm_pending_memory_session ON lcm_pending_memory(session,first_seq);
CREATE INDEX mail_conversation ON mail(recipient,sender,created_at);
CREATE INDEX mail_key ON mail(recipient,key) WHERE key IS NOT NULL;
CREATE INDEX mail_key_delivered ON mail(key,id) WHERE key IS NOT NULL AND delivered_at IS NOT NULL;
CREATE INDEX mail_key_undelivered ON mail(key,id) WHERE key IS NOT NULL AND delivered_at IS NULL;
CREATE INDEX mail_outbox_sender ON mail_outbox(sender,recipient,created_at);
CREATE INDEX mail_outbox_waiting ON mail_outbox(direction,peer,created_at) WHERE delivered_at IS NULL AND bounced_at IS NULL;
CREATE INDEX mail_outgoing ON mail(sender,recipient,created_at);
CREATE INDEX mail_waiting ON mail(recipient,position) WHERE
delivered_at IS NULL AND dropped_at IS NULL
;
CREATE INDEX mcp_editor_event_subscriptions_due ON mcp_editor_event_subscriptions(status,next_at);
CREATE INDEX mcp_editor_event_subscriptions_session ON mcp_editor_event_subscriptions(session);
CREATE INDEX mcp_event_subscriptions_due ON mcp_event_subscriptions(status,next_at);
CREATE INDEX mcp_event_subscriptions_session ON mcp_event_subscriptions(session);
CREATE INDEX mcp_resource_subscriptions_server ON mcp_resource_subscriptions(server, uri);
CREATE INDEX operations_compactions_active ON operations(target) WHERE kind='compaction' AND terminal_at IS NULL;
CREATE INDEX operations_expiry ON operations(terminal_at) WHERE terminal_at IS NOT NULL;
CREATE INDEX operations_turn ON operations(turn_id) WHERE turn_id IS NOT NULL;
CREATE INDEX paperclips_session ON paperclips(session);
CREATE INDEX pending_inputs_session ON pending_inputs(session,seq);
CREATE INDEX photon_reactions_recent
      ON photon_reactions(session, server, recipient, attempted_at);
CREATE INDEX provider_requests_head ON provider_requests(head_hash,model,id);
CREATE INDEX provider_requests_session_finished ON provider_requests(session,id,finished_ms);
CREATE INDEX proxy_files_created
  ON proxy_files(created);
CREATE INDEX proxy_files_last_used
  ON proxy_files(last_used);
CREATE INDEX proxy_responses_last_used
  ON proxy_responses(last_used);
CREATE INDEX proxy_turns_last_used
  ON proxy_turns(last_used);
CREATE INDEX question_sets_session_status
  ON question_sets(session, status, created_at);
CREATE INDEX question_sets_target_status
  ON question_sets(target_session, status, created_at)
  WHERE target_session IS NOT NULL;
CREATE INDEX quota_sample_latest
 ON quota_sample(account, provider, limit_id, id);
CREATE INDEX schedules_due ON schedules(next_at);
CREATE INDEX schedules_session ON schedules(session);
CREATE INDEX session_creation_deleted ON session_creation(deleted_at) WHERE deleted_at IS NOT NULL;
CREATE INDEX session_family_parent ON session_family(parent);
CREATE INDEX session_profile_renames_session ON session_profile_renames(session);
CREATE INDEX session_profiles_provider ON session_profiles(provider);
CREATE UNIQUE INDEX session_selection_preference ON session_selection(session,kind,preference_key);
CREATE INDEX session_visits_expiry ON session_visits(created_at);
CREATE INDEX sessions_activity ON sessions(activity_seq DESC);
CREATE INDEX sessions_started_by ON sessions(started_by) WHERE started_by IS NOT NULL;
CREATE INDEX shell_commands_delivery ON shell_commands(session,delivery,history_seq);
CREATE INDEX shell_commands_pending ON shell_commands(session,history_seq);
CREATE INDEX snapcompact_frames_created ON snapcompact_frames(created_at);
CREATE INDEX submission_events_session ON submission_events(session,seq);
CREATE INDEX transcript_calls_position ON transcript_calls(session,seq);
CREATE INDEX transcript_calls_seq ON transcript_calls(seq);
CREATE INDEX transcript_entries_pending ON transcript(seq) WHERE calls_indexed=0 OR summary_indexed=0;
CREATE INDEX transcript_fits ON transcript(session,seq) WHERE row_class='image_fit';
CREATE INDEX transcript_images ON transcript(session,seq) WHERE instr(payload,CAST('stored_data' AS BLOB))>0;
CREATE INDEX transcript_pending_class ON transcript(seq) WHERE row_class IS NULL;
CREATE INDEX transcript_pending_kind ON transcript(seq) WHERE row_class='user' AND row_kind IS NULL;
CREATE INDEX transcript_quarantine_session ON transcript_quarantine(session);
CREATE INDEX transcript_rewrites_position ON transcript_rewrites(session, seq);
CREATE INDEX transcript_session ON transcript(session,seq);
CREATE INDEX transcript_unsent ON transcript(session,seq) WHERE first_sent_by IS NULL;
CREATE INDEX transcript_uploads ON transcript(session,seq) WHERE row_class='user' AND instr(payload,CAST('user_image' AS BLOB))>0;
CREATE INDEX transcript_users ON transcript(session,seq) WHERE row_class IN ('user','image_fit');
CREATE INDEX webhook_delivered_before ON webhook_deliveries(hook,id) WHERE delivered_at IS NOT NULL;
CREATE INDEX webhook_deliveries_hook ON webhook_deliveries(hook,id);
CREATE UNIQUE INDEX webhook_event_key ON webhook_deliveries(hook,event_key) WHERE event_key IS NOT NULL;
CREATE INDEX webhook_hooks_session ON webhook_hooks(session);
CREATE INDEX webhook_received ON webhook_deliveries(received_at,id);
CREATE INDEX webhook_session_received ON webhook_deliveries(session,received_at,id);
CREATE INDEX work_active_cwd_id ON work(cwd,id) WHERE status='active';
CREATE INDEX work_cwd_id ON work(cwd,id);
CREATE INDEX work_parent ON work(parent);
CREATE INDEX work_session ON work(session);
CREATE INDEX workspace_links_grp ON workspace_links(grp);
CREATE TRIGGER ask_places_add AFTER INSERT ON ask_places
BEGIN
  UPDATE ask_vectors SET places=places+1 WHERE id=NEW.vector_id;
END;
CREATE TRIGGER ask_places_remove AFTER DELETE ON ask_places
BEGIN
  UPDATE ask_vectors SET places=places-1 WHERE id=OLD.vector_id;
  DELETE FROM ask_vectors WHERE id=OLD.vector_id AND places=0;
END;
CREATE TRIGGER ask_sessions_drop AFTER DELETE ON ask_sessions
BEGIN
  INSERT INTO ask_dropped(id) VALUES(OLD.id);
END;
CREATE TRIGGER cells_stats AFTER INSERT ON cells WHEN NOT EXISTS(SELECT 1 FROM stats_backfill b WHERE b.source='cells' AND NEW.rowid>b.counted_through AND NEW.rowid<=b.watermark) AND (unixepoch(NEW.created_at) IS NOT NULL) BEGIN INSERT INTO stats_hours(hour_ms,kind,name,count) SELECT unixepoch(NEW.created_at)/3600*3600000,'cell','',1 WHERE NOT EXISTS(SELECT 1 FROM sessions s WHERE s.id=NEW.session AND s.stage='importing') ON CONFLICT(hour_ms,kind,name) DO UPDATE SET count=count+excluded.count; END;
CREATE TRIGGER discord_memory_attached AFTER INSERT ON discord_bots
BEGIN
  INSERT OR IGNORE INTO discord_memory_epochs(session,epoch)
  VALUES(NEW.session,lower(hex(randomblob(16))));
END;
CREATE TRIGGER discord_memory_detached AFTER DELETE ON discord_bots
BEGIN
  UPDATE discord_memory_epochs SET epoch=lower(hex(randomblob(16))) WHERE session=OLD.session;
END;
CREATE TRIGGER discord_memory_token_changed
AFTER UPDATE OF token ON discord_bots WHEN OLD.token<>NEW.token
BEGIN
  UPDATE discord_memory_epochs SET epoch=lower(hex(randomblob(16))) WHERE session=NEW.session;
END;
CREATE TRIGGER effective_extension_default_off
AFTER UPDATE OF default_enabled ON session_effective_extension_grants
WHEN NEW.default_enabled=0 AND NOT EXISTS (
  SELECT 1 FROM session_extensions WHERE session=NEW.session AND name=NEW.name AND enabled=1
)
BEGIN
  DELETE FROM session_effective_extension_grants WHERE session=NEW.session AND name=NEW.name;
END;
CREATE TRIGGER effective_extension_disable_insert
AFTER INSERT ON session_extensions WHEN NEW.enabled=0
BEGIN
  DELETE FROM session_effective_extension_grants WHERE session=NEW.session AND name=NEW.name;
END;
CREATE TRIGGER effective_extension_disable_update
AFTER UPDATE OF enabled ON session_extensions WHEN NEW.enabled=0
BEGIN
  DELETE FROM session_effective_extension_grants WHERE session=NEW.session AND name=NEW.name;
END;
CREATE TRIGGER effective_extension_inherit
AFTER DELETE ON session_extensions
BEGIN
  DELETE FROM session_effective_extension_grants WHERE session=OLD.session AND name=OLD.name AND default_enabled=0;
END;
CREATE TRIGGER input_turns_ended_stats AFTER UPDATE OF state ON input_turns WHEN NOT EXISTS(SELECT 1 FROM stats_backfill b WHERE b.source='input_turns' AND NEW.rowid>b.counted_through AND NEW.rowid<=b.watermark) AND (OLD.state='running' AND NEW.state<>'running') BEGIN INSERT INTO stats_hours(hour_ms,kind,name,count) SELECT NEW.started_at/3600000*3600000,'ended',NEW.state,1 FROM sessions s WHERE s.id=NEW.session AND s.stage<>'importing' ON CONFLICT(hour_ms,kind,name) DO UPDATE SET count=count+excluded.count; END;
CREATE TRIGGER input_turns_stats AFTER INSERT ON input_turns WHEN NOT EXISTS(SELECT 1 FROM stats_backfill b WHERE b.source='input_turns' AND NEW.rowid>b.counted_through AND NEW.rowid<=b.watermark) BEGIN INSERT INTO stats_hours(hour_ms,kind,name,count) SELECT NEW.started_at/3600000*3600000,k.kind,k.name,1 FROM (SELECT 'turn' AS kind,'' AS name UNION ALL SELECT 'ended',NEW.state WHERE NEW.state<>'running') AS k JOIN sessions s ON s.id=NEW.session AND s.stage<>'importing' WHERE true ON CONFLICT(hour_ms,kind,name) DO UPDATE SET count=count+excluded.count; END;
CREATE TRIGGER kernel_records_update INSTEAD OF UPDATE ON kernel_records BEGIN
      UPDATE kernel_links SET pid=NEW.pid,pgid=NEW.pgid,leader=NEW.leader,epoch=NEW.epoch,out_seq=NEW.out_seq,groups=NEW.groups WHERE kernel=OLD.kernel;
      UPDATE kernel_stages SET pid=NEW.pid,pgid=NEW.pgid,leader=NEW.leader,epoch=NEW.epoch,out_seq=NEW.out_seq,groups=NEW.groups WHERE kernel=OLD.kernel;
    END;
CREATE TRIGGER link_revision_delete AFTER DELETE ON workspace_links BEGIN UPDATE link_revision_clock SET value=value+1 WHERE id=1; INSERT OR REPLACE INTO link_revisions SELECT workspace,(SELECT value FROM link_revision_clock WHERE id=1) FROM workspace_links WHERE grp=OLD.grp; INSERT OR REPLACE INTO link_revisions VALUES(OLD.workspace,(SELECT value FROM link_revision_clock WHERE id=1)); END;
CREATE TRIGGER link_revision_insert AFTER INSERT ON workspace_links BEGIN UPDATE link_revision_clock SET value=value+1 WHERE id=1; INSERT OR REPLACE INTO link_revisions SELECT workspace,(SELECT value FROM link_revision_clock WHERE id=1) FROM workspace_links WHERE grp=NEW.grp; END;
CREATE TRIGGER link_revision_update AFTER UPDATE OF grp ON workspace_links BEGIN UPDATE link_revision_clock SET value=value+1 WHERE id=1; INSERT OR REPLACE INTO link_revisions SELECT workspace,(SELECT value FROM link_revision_clock WHERE id=1) FROM workspace_links WHERE grp IN (OLD.grp,NEW.grp); END;
CREATE TRIGGER mcp_editor_event_subscriptions_capacity
BEFORE INSERT ON mcp_editor_event_subscriptions
WHEN (SELECT count(*) FROM mcp_event_subscriptions) + (SELECT count(*) FROM mcp_editor_event_subscriptions) >= 4096
  OR (SELECT count(*) FROM mcp_event_subscriptions WHERE session=NEW.session) + (SELECT count(*) FROM mcp_editor_event_subscriptions WHERE session=NEW.session) >= 1024
BEGIN
 SELECT RAISE(ABORT, 'MCP Events stored subscription capacity exceeded');
END;
CREATE TRIGGER mcp_editor_resource_subscriptions_capacity
BEFORE INSERT ON mcp_editor_resource_subscriptions
WHEN (SELECT count(*) FROM mcp_resource_subscriptions) + (SELECT count(*) FROM mcp_editor_resource_subscriptions) >= 4096
  OR (SELECT count(*) FROM mcp_resource_subscriptions WHERE session=NEW.session) + (SELECT count(*) FROM mcp_editor_resource_subscriptions WHERE session=NEW.session) >= 64
BEGIN
 SELECT RAISE(ABORT, 'MCP resource subscription capacity exceeded');
END;
CREATE TRIGGER mcp_event_subscriptions_capacity
BEFORE INSERT ON mcp_event_subscriptions
WHEN (SELECT count(*) FROM mcp_event_subscriptions) >= 4096
  OR (SELECT count(*) FROM mcp_event_subscriptions WHERE session=NEW.session) >= 1024
BEGIN
 SELECT RAISE(ABORT, 'MCP Events stored subscription capacity exceeded');
END;
CREATE TRIGGER mcp_resource_subscriptions_capacity
BEFORE INSERT ON mcp_resource_subscriptions
WHEN (SELECT count(*) FROM mcp_resource_subscriptions) >= 4096
  OR (SELECT count(*) FROM mcp_resource_subscriptions WHERE session=NEW.session) >= 64
BEGIN
 SELECT RAISE(ABORT, 'MCP resource subscription capacity exceeded');
END;
CREATE TRIGGER provider_requests_usage AFTER INSERT ON provider_requests WHEN (SELECT stage FROM sessions WHERE id=NEW.session)<>'importing' BEGIN INSERT INTO usage_hours(hour_ms,profile,provider,account,model,kind,calls,errors,input_tokens,cached_input_tokens,cache_creation_tokens,output_tokens,reasoning_tokens) VALUES(NEW.finished_ms/3600000*3600000,NEW.profile,NEW.provider,COALESCE(NEW.account,''),NEW.model,NEW.kind,1,NEW.outcome<>'ok',COALESCE(NEW.input_tokens,0),COALESCE(NEW.cached_input_tokens,0),COALESCE(NEW.cache_creation_tokens,0),COALESCE(NEW.output_tokens,0),COALESCE(NEW.reasoning_tokens,0)) ON CONFLICT(hour_ms,profile,provider,account,model,kind) DO UPDATE SET calls=calls+1,errors=errors+excluded.errors,input_tokens=input_tokens+excluded.input_tokens,cached_input_tokens=cached_input_tokens+excluded.cached_input_tokens,cache_creation_tokens=cache_creation_tokens+excluded.cache_creation_tokens,output_tokens=output_tokens+excluded.output_tokens,reasoning_tokens=reasoning_tokens+excluded.reasoning_tokens; END;
CREATE TRIGGER session_extension_revoke
AFTER UPDATE OF enabled ON session_extensions WHEN NEW.enabled=0
BEGIN
  DELETE FROM session_extension_grants WHERE session=NEW.session AND name=NEW.name;
END;
CREATE TRIGGER sessions_stats AFTER INSERT ON sessions WHEN NOT EXISTS(SELECT 1 FROM stats_backfill b WHERE b.source='sessions' AND NEW.rowid>b.counted_through AND NEW.rowid<=b.watermark) AND (NEW.stage<>'importing') BEGIN INSERT INTO stats_hours(hour_ms,kind,name,count) VALUES(COALESCE(NEW.created_at,CAST(unixepoch('subsec')*1000 AS INTEGER))/3600000*3600000,'session',NEW.cwd,1) ON CONFLICT(hour_ms,kind,name) DO UPDATE SET count=count+excluded.count; END;
CREATE TRIGGER transcript_calls_stats AFTER INSERT ON transcript_calls WHEN NOT EXISTS(SELECT 1 FROM stats_backfill b WHERE b.source='transcript_calls' AND NEW.rowid>b.counted_through AND NEW.rowid<=b.watermark) BEGIN INSERT INTO stats_hours(hour_ms,kind,name,count) SELECT t.timestamp/3600000*3600000,'tool',NEW.name,1 FROM transcript t JOIN sessions s ON s.id=t.session AND s.stage<>'importing' AND t.timestamp>=COALESCE(s.created_at,0) WHERE t.seq=NEW.seq AND t.timestamp IS NOT NULL ON CONFLICT(hour_ms,kind,name) DO UPDATE SET count=count+excluded.count; END;
CREATE TRIGGER transcript_profile_insert AFTER INSERT ON transcript WHEN NEW.provider IS NOT NULL BEGIN INSERT OR IGNORE INTO session_profiles(session,provider) VALUES(NEW.session,NEW.provider); END;
CREATE TRIGGER transcript_profile_update AFTER UPDATE OF provider ON transcript WHEN NEW.provider IS NOT NULL BEGIN INSERT OR IGNORE INTO session_profiles(session,provider) VALUES(NEW.session,NEW.provider); END;
CREATE TRIGGER transcript_rewrite_delete AFTER DELETE ON transcript BEGIN INSERT INTO transcript_rewrites(session,seq) VALUES(OLD.session,OLD.seq); END;
CREATE TRIGGER transcript_rewrite_insert AFTER INSERT ON transcript WHEN EXISTS(SELECT 1 FROM transcript WHERE session=NEW.session AND seq>NEW.seq) BEGIN INSERT INTO transcript_rewrites(session,seq) VALUES(NEW.session,NEW.seq); END;
CREATE TRIGGER transcript_rewrite_update AFTER UPDATE OF session,seq,payload,timestamp,provider,thought_ms,phase,stamped,row_class ON transcript BEGIN INSERT INTO transcript_rewrites(session,seq) VALUES(OLD.session,OLD.seq); INSERT INTO transcript_rewrites(session,seq) VALUES(NEW.session,NEW.seq); END;
CREATE TRIGGER transcript_rewrites_forget AFTER DELETE ON sessions BEGIN DELETE FROM transcript_rewrites WHERE session=OLD.id; END;
CREATE TRIGGER transcript_stats AFTER INSERT ON transcript WHEN NOT EXISTS(SELECT 1 FROM stats_backfill b WHERE b.source='transcript' AND NEW.seq>b.counted_through AND NEW.seq<=b.watermark) AND (NEW.timestamp IS NOT NULL AND (NEW.row_class='user' AND NEW.row_kind IS NOT NULL OR NEW.thought_ms>0)) BEGIN INSERT INTO stats_hours(hour_ms,kind,name,count) SELECT hour_ms,kind,'',count FROM (SELECT NEW.timestamp/3600000*3600000 AS hour_ms,CASE WHEN NEW.row_class<>'user' THEN 'thought' WHEN NOT json_valid(NEW.row_kind) OR EXISTS(SELECT 1 FROM session_family f WHERE f.session=NEW.session) THEN NULL WHEN json_extract(NEW.row_kind,'$.kind')='said' AND json_extract(NEW.row_kind,'$.shown') IS NULL THEN 'typed' WHEN json_extract(NEW.row_kind,'$.kind')='note' AND json_extract(NEW.row_kind,'$.origin')='note' AND substr(json_extract(NEW.row_kind,'$.body'),1,36)='The user stopped this response here.' THEN 'stop' END AS kind,CASE WHEN NEW.row_class='user' THEN 1 ELSE NEW.thought_ms END AS count FROM sessions s WHERE s.id=NEW.session AND s.stage<>'importing' AND NEW.timestamp>=COALESCE(s.created_at,0)) WHERE kind IS NOT NULL ON CONFLICT(hour_ms,kind,name) DO UPDATE SET count=count+excluded.count; END;
CREATE TRIGGER transcript_summary_delete AFTER DELETE ON transcript BEGIN UPDATE sessions SET transcript_count=transcript_count-1 WHERE id=OLD.session; END;
CREATE TRIGGER transcript_summary_insert AFTER INSERT ON transcript BEGIN UPDATE sessions SET transcript_count=COALESCE(transcript_count,0)+1 WHERE id=NEW.session; END;
CREATE TRIGGER transcript_text_delete AFTER DELETE ON transcript BEGIN DELETE FROM transcript_text WHERE rowid=OLD.seq; DELETE FROM transcript_text_pending WHERE seq=OLD.seq; END;
CREATE TRIGGER transcript_text_insert AFTER INSERT ON transcript BEGIN INSERT OR IGNORE INTO transcript_text_pending(seq) VALUES(NEW.seq); END;
CREATE TRIGGER transcript_text_update AFTER UPDATE OF payload ON transcript BEGIN DELETE FROM transcript_text WHERE rowid=OLD.seq; INSERT OR IGNORE INTO transcript_text_pending(seq) VALUES(NEW.seq); END;

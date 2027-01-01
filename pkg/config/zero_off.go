package config

import (
	"fmt"

	"github.com/knadh/koanf/v2"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// intKey names one integer setting by its config path.
type intKey struct {
	path string
	v    *int
}

// offKeys are the settings where an explicit 0 turns the thing off; a key left
// out keeps Defaults().
func offKeys(cfg *Config) []intKey {
	d := &cfg.DirectorService
	return []intKey{
		{"sieve.sieve_scripts_lock_wait", &cfg.Sieve.ScriptsLockWait},
		{"threading.threading_cache_idle", &cfg.Threading.ThreadingCacheIdle},
		{"storage.storage_lock_stale_timeout", &cfg.Storage.LockStaleTimeout},
		{"storage.mail_cache_purge_delete_percentage", &cfg.Storage.MailCachePurgeDeletePercentage},
		{"storage.mail_cache_purge_continued_percentage", &cfg.Storage.MailCachePurgeContinuedPercentage},
		{"storage.mail_index_log_rotate_min_age", &cfg.Storage.MailIndexLogRotateMinAge},
		{"storage.mail_index_log2_max_age", &cfg.Storage.MailIndexLog2MaxAge},
		{"storage.mail_index_keep_idle", &cfg.Storage.MailIndexKeepIdle},
		{"storage.max_concurrent_writes", &cfg.Storage.MaxConcurrentWrites},
		{"auth_service.auth_startup_wait", &cfg.AuthService.StartupWaitSeconds},
		{"locks_client.locks_client_startup_wait", &cfg.LocksClient.StartupWaitSeconds},
		{"auth_client.auth_client_pool_size", &cfg.AuthClient.PoolSize},
		{"auth_client.auth_client_pool_idle_timeout", &cfg.AuthClient.PoolIdleTimeoutSecs},
		{"login.transient_retries", &cfg.Login.TransientRetries},
		{"login.transient_relogin_cap", &cfg.Login.TransientReloginCap},
		{"login.lookup_hold_max", &cfg.Login.LookupHoldMax},
		{"login.lookup_hold_backoff_ms", &cfg.Login.LookupHoldBackoffMs},
		{"login.session_sync_interval", &cfg.Login.SessionSyncInterval},
		{"login.session_grace_period", &cfg.Login.SessionGracePeriod},
		{"internal_tls.session_cache_size", &cfg.InternalTLS.SessionCacheSize},
		{"internal_tls.session_cache_ttl", &cfg.InternalTLS.SessionCacheTTL},
		{"auth_service.shutdown.session_grace_period", &cfg.AuthService.Shutdown.SessionGracePeriod},
		{"jmap_login_service.backend_retry_window", &cfg.JMAPLoginService.BackendRetryWindow},
		{"jmap_login_service.push_reconnect_window", &cfg.JMAPLoginService.PushReconnectWindow},
		{"jmap_login_service.backend_user_timeout", &cfg.JMAPLoginService.BackendUserTimeout},
		{"login.backend_resume_window", &cfg.Login.BackendResumeWindow},
		{"login.backend_leave_wait", &cfg.Login.BackendLeaveWait},
		{"login.backend_user_timeout", &cfg.Login.BackendUserTimeout},
		{"login.backend_reroutes", &cfg.Login.BackendReroutes},
		{"warden_service.shutdown.session_grace_period", &cfg.WardenService.Shutdown.SessionGracePeriod},
		{"locks_service.shutdown.session_grace_period", &cfg.LocksService.Shutdown.SessionGracePeriod},
		{"director_service.shutdown.session_grace_period", &d.Shutdown.SessionGracePeriod},
		{"director_service.write_timeout", &d.WriteTimeout},
		{"director_service.anti_entropy_interval", &d.AntiEntropyInterval},
		{"director_service.tombstone_ttl", &d.TombstoneTTL},
		{"director_service.user_kick_delay", &d.UserKickDelay},
		{"director_service.max_parallel_kicks", &d.MaxParallelKicks},
		{"director_service.max_parallel_moves", &d.MaxParallelMoves},
		{"director_service.backend_expire", &d.BackendExpire},
		{"director_service.backend_unreachable_reporters", &d.BackendUnreachableReporters},
		{"director_service.backend_unreachable_window", &d.BackendUnreachableWindow},
		{"director_service.min_members", &d.MinMembers},
		{"director_service.seed_poll_interval", &d.SeedPollInterval},
		{"director_service.join_ready_wait", &d.JoinReadyWait},
		{"director_service.user_kill_confirm_grace", &d.UserKillConfirmGrace},
		{"director_service.director_domain_rebalance_percent", &d.DomainRebalancePercent},
		{"director_service.director_domain_rebalance_cooldown", &d.DomainRebalanceCooldown},
		{"director_service.director_domain_rebalance_min_sessions", &d.DomainRebalanceMinSessions},
		{"general.limits.mail_max_userip_connections", &cfg.General.Limits.MaxUserIPConnections},
		{"protocol.imap.imap_idle_notify_interval", &cfg.Protocol.IMAP.IdleNotifyInterval},
		{"protocol.imap.imap_max_line_length", &cfg.Protocol.IMAP.MaxLineLength},
		{"protocol.jmap.jmap_max_calls_in_request", &cfg.Protocol.JMAP.MaxCallsInRequest},
		{"protocol.jmap.jmap_max_objects_in_get", &cfg.Protocol.JMAP.MaxObjectsInGet},
		{"protocol.jmap.jmap_max_objects_in_set", &cfg.Protocol.JMAP.MaxObjectsInSet},
		{"protocol.jmap.jmap_query_max_limit", &cfg.Protocol.JMAP.QueryMaxLimit},
		{"protocol.jmap.jmap_max_query_folders", &cfg.Protocol.JMAP.MaxQueryFolders},
		{"protocol.jmap.jmap_snippet_max_chars", &cfg.Protocol.JMAP.SnippetMaxChars},
		{"protocol.jmap.jmap_submission_ttl_seconds", &cfg.Protocol.JMAP.SubmissionTTLSeconds},
		{"protocol.jmap.jmap_push_poll", &cfg.Protocol.JMAP.PushPoll},
		{"protocol.jmap.jmap_websocket_timeout", &cfg.Protocol.JMAP.WebSocketTimeout},
		{"protocol.jmap.jmap_websocket_ticket_ttl", &cfg.Protocol.JMAP.WebSocketTicketTTL},
		{"protocol.jmap.jmap_limit_retry_after", &cfg.Protocol.JMAP.LimitRetryAfter},
		{"protocol.lmtp.lmtp_max_recipients", &cfg.Protocol.LMTP.MaxRecipients},
		{"protocol.submission.submission_max_recipients", &cfg.Protocol.Submission.MaxRecipients},
		{"protocol.managesieve.max_invalid_commands", &cfg.Protocol.ManageSieve.MaxInvalidCommands},
		{"sieve.sieve_max_script_size", &cfg.Sieve.MaxScriptSize},
		{"sieve.sieve_max_redirects", &cfg.Sieve.MaxRedirects},
		{"sieve.sieve_send_rate_limit", &cfg.Sieve.SendRateLimit},
		{"sieve.sieve_redirect_duplicate_period", &cfg.Sieve.RedirectDuplicatePeriod},
		{"sieve.sieve_max_num_scripts", &cfg.Sieve.MaxScripts},
		{"sieve.sieve_max_storage", &cfg.Sieve.MaxStorage},
		{"sieve.sieve_max_actions", &cfg.Sieve.MaxActions},
		{"sieve.sieve_duplicate_max_period", &cfg.Sieve.DuplicateMaxPeriod},
		{"sieve.sieve_vacation_min_period", &cfg.Sieve.VacationMinPeriod},
		{"sieve.sieve_vacation_max_period", &cfg.Sieve.VacationMaxPeriod},
		{"sieve.sieve_vacation_default_period", &cfg.Sieve.VacationDefaultPeriod},
		{"acl.acl_cache_ttl", &cfg.ACL.CacheTTL},
		{"auth.auth_failure_delay", &cfg.Auth.FailureDelaySeconds},
		{"auth.internal_failure_delay_ms", &cfg.Auth.InternalFailureDelayMs},
		{"auth.cache.auth_cache_ttl", &cfg.Auth.Cache.TTLSeconds},
		{"auth.cache.auth_cache_negative_ttl", &cfg.Auth.Cache.NegativeTTLSeconds},
		{"auth.cache.auth_cache_outage_ttl", &cfg.Auth.Cache.OutageTTLSeconds},
		{"quota.quota_clone_flush_delay", &cfg.Quota.CloneFlushDelay},
		{"quota_status.alias_max_hops", &cfg.QuotaStatus.AliasMaxHops},
		{"fts.fts_flatcurve_min_term_size", &cfg.FTS.FlatcurveMinTermSize},
		{"fts.fts_flatcurve_optimize_limit", &cfg.FTS.FlatcurveOptimizeLimit},
		{"fts.fts_flatcurve_rotate_count", &cfg.FTS.FlatcurveRotateCount},
		{"fts.fts_flatcurve_rotate_time", &cfg.FTS.FlatcurveRotateTimeMsecs},
		{"fts.fts_handle_idle_timeout", &cfg.FTS.HandleIdleTimeoutSecs},
		{"fts.fts_index_reconcile_after_ms", &cfg.FTS.IndexReconcileAfterMs},
		{"fts.fts_index_write_idle_ms", &cfg.FTS.IndexWriteIdleMs},
		{"fts.fts_search_first_index_grace", &cfg.FTS.SearchFirstIndexGraceSecs},
		{"fts.fts_autoindex_max_recent_msgs", &cfg.FTS.AutoindexMaxRecentMsgs},
		{"fts.fts_detection_min_runes", &cfg.FTS.DetectionMinRunes},
		{"backend_register.vhosts", &cfg.BackendRegister.Vhosts},
	}
}

// requiredKeys are the settings that have no "off": an explicit 0 is refused,
// a key left out keeps Defaults().
func requiredKeys(cfg *Config) []intKey {
	d := &cfg.DirectorService
	return []intKey{
		{"protocol.pop3.pop3_idle_timeout", &cfg.Protocol.POP3.IdleTimeout},
		{"fts.fts_search_poll_interval_ms", &cfg.FTS.SearchPollIntervalMs},
		{"fts.fts_search_stall_timeout_ms", &cfg.FTS.SearchStallTimeoutMs},
		{"fts.fts_index_busy_retries", &cfg.FTS.IndexBusyRetries},
		{"fts.fts_index_busy_retry_delay_ms", &cfg.FTS.IndexBusyRetryDelayMs},
		{"fts.fts_index_busy_retry_max_delay", &cfg.FTS.IndexBusyRetryMaxDelay},
		{"fts.fts_index_db_lock_attempts", &cfg.FTS.IndexDBLockAttempts},
		{"fts.fts_index_db_lock_retry_delay_ms", &cfg.FTS.IndexDBLockRetryDelayMs},
		{"protocol.pop3.pop3_max_bad_commands", &cfg.Protocol.POP3.MaxBadCommands},
		{"storage.mail_lock_ttl", &cfg.Storage.MailLockTTL},
		{"storage.mail_lock_wait", &cfg.Storage.MailLockWait},
		{"storage.maildir_uidlist_lock_wait", &cfg.Storage.MaildirUIDListLockWait},
		{"storage.maildir_crypt_swap_lock_wait", &cfg.Storage.MaildirCryptSwapLockWait},
		{"storage.index_stump_lock_wait_ms", &cfg.Storage.IndexStumpLockWaitMs},
		{"storage.index_log_lock_wait", &cfg.Storage.IndexLogLockWait},
		{"storage.index_guid_rebuild_lock_wait", &cfg.Storage.IndexGUIDRebuildLockWait},
		{"storage.autoexpunge_batch", &cfg.Storage.AutoexpungeBatch},
		{"threading.threading_lock_ttl", &cfg.Threading.ThreadingLockTTL},
		{"threading.threading_lock_wait", &cfg.Threading.ThreadingLockWait},
		{"threading.threading_lock_timeout", &cfg.Threading.ThreadingLockTimeout},
		{"threading.threading_merge_lock_wait_ms", &cfg.Threading.ThreadingMergeLockWaitMs},
		{"sieve.sieve_scripts_lock_ttl", &cfg.Sieve.ScriptsLockTTL},
		{"protocol.jmap.jmap_lock_ttl", &cfg.Protocol.JMAP.LockTTL},
		{"protocol.jmap.jmap_lock_wait", &cfg.Protocol.JMAP.LockWait},
		{"backend_api.index_rebuild_lock_ttl", &cfg.BackendAPI.IndexRebuildLockTTL},
		{"warden_service.redis_op_timeout", &cfg.WardenService.RedisOpTimeout},
		{"warden_service.redis_probe_timeout", &cfg.WardenService.RedisProbeTimeout},
		{"warden_service.redis_scan_count", &cfg.WardenService.RedisScanCount},
		{"warden_service.session_ttl", &cfg.WardenService.SessionTTL},
		{"warden_service.sweep_interval", &cfg.WardenService.SweepInterval},
		{"warden_service.subscriber_outbox", &cfg.WardenService.SubscriberOutbox},
		{"warden_service.client_dial_timeout", &cfg.WardenService.ClientDialTimeout},
		{"warden_service.client_attempts", &cfg.WardenService.ClientAttempts},
		{"backend_api.index_rebuild_lock_wait", &cfg.BackendAPI.IndexRebuildLockWait},
		{"fts.fts_index_lock_ttl", &cfg.FTS.IndexLockTTL},
		{"fts.fts_index_lock_wait", &cfg.FTS.IndexLockWait},
		{"backend_api.crypt_job_lock_ttl", &cfg.BackendAPI.CryptJobLockTTL},
		{"backend_api.crypt_job_lock_wait", &cfg.BackendAPI.CryptJobLockWait},
		{"backend_api.user_lock_ttl", &cfg.BackendAPI.UserLockTTL},
		{"backend_api.user_lock_wait", &cfg.BackendAPI.UserLockWait},
		{"storage.mdbox_rebuild_lock_ttl", &cfg.Storage.MdboxRebuildLockTTL},
		{"storage.mdbox_rebuild_lock_wait", &cfg.Storage.MdboxRebuildLockWait},
		{"storage.virtual_sync_lock_ttl", &cfg.Storage.VirtualSyncLockTTL},
		{"storage.virtual_sync_lock_wait", &cfg.Storage.VirtualSyncLockWait},
		{"dict_service.dict_file_lock_wait", &cfg.DictService.DictFileLockWait},
		{"threading.threading_backfill_timeout", &cfg.Threading.ThreadingBackfillTimeout},
		{"threading.threading_late_lock_wait_ms", &cfg.Threading.ThreadingLateLockWaitMs},
		{"threading.threading_late_max", &cfg.Threading.ThreadingLateMax},
		{"general.haproxy.timeout", &cfg.General.HAProxy.Timeout},
		{"threading.threading_max_thread", &cfg.Threading.ThreadingMaxThread},
		{"general.startup_dial_retries", &cfg.General.StartupDialRetries},
		{"sasl_login.haproxy_timeout", &cfg.SASLLogin.HAProxyTimeout},
		{"managesieve_login_service.haproxy_timeout", &cfg.ManageSieveLoginService.HAProxyTimeout},
		{"protocol.jmap.jmap_max_concurrent_requests", &cfg.Protocol.JMAP.MaxConcurrentRequests},
		{"protocol.jmap.jmap_upload_ttl", &cfg.Protocol.JMAP.UploadTTL},
		{"protocol.lmtp.read_timeout", &cfg.Protocol.LMTP.ReadTimeout},
		{"protocol.lmtp.write_timeout", &cfg.Protocol.LMTP.WriteTimeout},
		{"protocol.lmtp.proxy.lmtp_proxy_timeout", &cfg.Protocol.LMTP.Proxy.ProxyTimeout},
		{"protocol.lmtp.rate_limit.rate_limit_per_recipient_burst", &cfg.Protocol.LMTP.RateLimit.PerRecipientBurst},
		{"protocol.lmtp.rate_limit.rate_limit_per_recipient_window_seconds", &cfg.Protocol.LMTP.RateLimit.PerRecipientWindowSeconds},
		{"protocol.submission.max_line_length", &cfg.Protocol.Submission.MaxLineLength},
		{"protocol.submission.relay.submission_relay_port", &cfg.Protocol.Submission.Relay.Port},
		{"protocol.submission.relay.submission_relay_connect_timeout", &cfg.Protocol.Submission.Relay.ConnectTimeout},
		{"protocol.submission.relay.submission_relay_command_timeout", &cfg.Protocol.Submission.Relay.CommandTimeout},
		{"protocol.managesieve.managesieve_max_line_length", &cfg.Protocol.ManageSieve.MaxLineLength},
		{"sieve.sieve_submission_timeout", &cfg.Sieve.SubmissionTimeout},
		{"sieve.sieve_pipe_exec_timeout", &cfg.Sieve.PipeExecTimeout},
		{"sieve.sieve_filter_exec_timeout", &cfg.Sieve.FilterExecTimeout},
		{"sieve.sieve_execute_exec_timeout", &cfg.Sieve.ExecuteExecTimeout},
		{"auth.auth_max_attempts", &cfg.Auth.MaxAttempts},
		{"auth.policy.timeout_ms", &cfg.Auth.Policy.TimeoutMs},
		{"auth.token.ttl_seconds", &cfg.Auth.Token.TTLSeconds},
		{"auth.cache.backend_lookup_timeout", &cfg.Auth.Cache.BackendLookupTimeout},
		{"auth.cache.backend_unreachable_hold", &cfg.Auth.Cache.BackendUnreachableHold},
		{"auth.cache.redis_op_timeout_ms", &cfg.Auth.Cache.RedisOpTimeoutMs},
		{"auth_client.auth_client_verify_timeout", &cfg.AuthClient.VerifyTimeout},
		{"auth_client.auth_client_request_timeout", &cfg.AuthClient.RequestTimeout},
		{"auth_client.auth_client_master_lookup_timeout", &cfg.AuthClient.MasterLookupTimeout},
		{"auth_client.auth_client_dial_timeout", &cfg.AuthClient.DialTimeout},
		{"auth_client.auth_client_write_timeout", &cfg.AuthClient.WriteTimeout},
		{"auth_client.auth_client_keepalive_idle", &cfg.AuthClient.KeepAliveIdle},
		{"auth_client.auth_client_keepalive_interval", &cfg.AuthClient.KeepAliveInterval},
		{"auth_client.auth_client_keepalive_count", &cfg.AuthClient.KeepAliveCount},
		{"auth_client.auth_client_reconnect_backoff_min_ms", &cfg.AuthClient.ReconnectBackoffMinMs},
		{"auth_client.auth_client_reconnect_backoff_max_ms", &cfg.AuthClient.ReconnectBackoffMaxMs},
		{"auth_client.auth_client_startup_backoff_min_ms", &cfg.AuthClient.StartupBackoffMinMs},
		{"auth_client.auth_client_startup_backoff_max_ms", &cfg.AuthClient.StartupBackoffMaxMs},
		{"auth_client.auth_client_pool_probe_after", &cfg.AuthClient.PoolProbeAfterSecs},
		{"auth_client.auth_client_pool_close_wait_ms", &cfg.AuthClient.PoolCloseWaitMs},
		{"login.transient_retry_backoff_ms", &cfg.Login.TransientRetryBackoffMs},
		{"login.login_proxy_timeout", &cfg.Login.LoginProxyTimeout},
		{"login.resume_held_commands", &cfg.Login.ResumeHeldCommands},
		{"login.login_greeting_timeout", &cfg.Login.LoginGreetingTimeout},
		{"login.pre_auth_timeout", &cfg.Login.PreAuthTimeout},
		{"login.auth_handshake_poll_ms", &cfg.Login.AuthHandshakePollMs},
		{"login.client_gone_grace", &cfg.Login.ClientGoneGrace},
		{"login.director_lookup_timeout", &cfg.Login.DirectorLookupTimeout},
		{"login.director_reconnect_backoff_min", &cfg.Login.DirectorReconnectBackoffMin},
		{"login.director_reconnect_backoff_max", &cfg.Login.DirectorReconnectBackoffMax},
		{"login.kick_reconnect_delay_ms", &cfg.Login.KickReconnectDelayMs},
		{"login.preamble_read_timeout", &cfg.Login.PreambleReadTimeout},
		{"login.compress_guard_refresh_ms", &cfg.Login.CompressGuardRefreshMs},
		{"login.compress_quiet_ms", &cfg.Login.CompressQuietMs},
		{"auth_service.sasl_exchange_ttl", &cfg.AuthService.SASLExchangeTTL},
		{"auth_service.startup_retry_delay_ms", &cfg.AuthService.StartupRetryDelayMs},
		{"auth_service.dial_check_timeout", &cfg.AuthService.DialCheckTimeout},
		{"auth_service.max_concurrent_requests", &cfg.AuthService.MaxConcurrentRequests},
		{"protocol.imap.shared_acl_lookup_timeout", &cfg.Protocol.IMAP.SharedACLLookupTimeout},
		{"protocol.submission.client_idle_timeout", &cfg.Protocol.Submission.ClientIdleTimeout},
		{"protocol.submission.write_timeout", &cfg.Protocol.Submission.WriteTimeout},
		{"protocol.lmtp.userdb_lookup_timeout", &cfg.Protocol.LMTP.UserdbLookupTimeout},
		{"protocol.lmtp.rate_counter_timeout", &cfg.Protocol.LMTP.RateCounterTimeout},
		{"director_service.ping_interval", &d.PingInterval},
		{"director_service.ping_timeout", &d.PingTimeout},
		{"director_service.seed_poll_idle_interval", &d.SeedPollIdleInterval},
		{"director_service.user_expire", &d.UserExpire},
		{"director_service.user_kill_timeout", &d.UserKillTimeout},
		{"director_service.director_domain_expire", &d.DomainExpire},
		{"director_service.director_domain_rebalance_interval", &d.DomainRebalanceInterval},
		{"director_service.flush_program_timeout", &d.FlushProgramTimeoutSeconds},
		{"director_service.backend_sync_cooldown", &d.BackendSyncCooldown},
		{"director_service.backend_tomb_ttl", &d.BackendTombTTL},
		{"director_service.flush_wait_delay", &d.FlushWaitDelay},
		{"director_service.kick_batch_pause_ms", &d.KickBatchPauseMs},
		{"director_service.peer_reconnect_backoff_min", &d.PeerReconnectBackoffMin},
		{"director_service.peer_reconnect_backoff_max", &d.PeerReconnectBackoffMax},
		{"director_service.peer_reconnect_first_wait_ms", &d.PeerReconnectFirstWaitMs},
		{"director_service.leave_flush_ms", &d.LeaveFlushMs},
		{"director_service.peer_dial_timeout", &d.PeerDialTimeout},
		{"director_service.dial_back_timeout", &d.DialBackTimeout},
		{"director_service.peer_fetch_timeout", &d.PeerFetchTimeout},
		{"director_service.peer_read_deadline", &d.PeerReadDeadline},
		{"director_service.peer_write_deadline", &d.PeerWriteDeadline},
		{"director_service.peer_quit_write_deadline", &d.PeerQuitWriteDeadline},
		{"director_service.tick_ms", &d.TickMs},
		{"director_service.user_kill_tick_min_ms", &d.UserKillTickMinMs},
		{"director_service.peer_probe_timeout_ms", &d.PeerProbeTimeoutMs},
		{"director_service.peer_dial_attempts", &d.PeerDialAttempts},
		{"director_service.peer_probe_attempts", &d.PeerProbeAttempts},
		{"director_service.backend_sync_mismatch_ticks", &d.BackendSyncMismatchTicks},
		{"director_service.ring_seen_window", &d.RingSeenWindow},
		{"director_service.domain_assign_attempts", &d.DomainAssignAttempts},
		{"director_service.backend_default_vhosts", &d.BackendDefaultVhosts},
		{"general.repeat_error_log_every", &cfg.General.RepeatErrorLogEvery},
		{"general.shutdown_timeout", &cfg.General.ShutdownTimeout},
		{"jmap_login_service.http_read_header_timeout", &cfg.JMAPLoginService.HTTPReadHeaderTimeout},
		{"jmap_login_service.http_timeout", &cfg.JMAPLoginService.HTTPTimeout},
		{"jmap_login_service.http_idle_timeout", &cfg.JMAPLoginService.HTTPIdleTimeout},
		{"jmap_login_service.backend_idle_conn_timeout", &cfg.JMAPLoginService.BackendIdleConnTimeout},
		{"jmap_login_service.backend_response_header_timeout", &cfg.JMAPLoginService.BackendResponseHeaderTimeout},
		{"jmap_login_service.backend_idle_conns", &cfg.JMAPLoginService.BackendIdleConns},
		{"jmap_login_service.shutdown_poll_ms", &cfg.JMAPLoginService.ShutdownPollMs},
		{"jmap_login_service.backend_dial_timeout", &cfg.JMAPLoginService.BackendDialTimeout},
		{"jmap_login_service.push_backend_ping", &cfg.JMAPLoginService.PushBackendPing},
		{"jmap_login_service.push_backend_silence", &cfg.JMAPLoginService.PushBackendSilence},
		{"jmap_login_service.kick_retry_ms", &cfg.JMAPLoginService.KickRetryMs},
		{"jmap_login_service.cors_max_age", &cfg.JMAPLoginService.CORSMaxAge},
		{"dict_service.dict_max_conns", &cfg.DictService.DictMaxConns},
		{"locks_client.locks_client_wait_pool_size", &cfg.LocksClient.WaitPoolSize},
		{"locks_client.locks_client_wait_deadline_margin", &cfg.LocksClient.WaitDeadlineMargin},
		{"locks_client.locks_client_dial_timeout", &cfg.LocksClient.DialTimeoutSeconds},
		{"locks_client.locks_client_default_wait", &cfg.LocksClient.DefaultWait},
		{"locks_client.locks_client_busy_backoff_max_ms", &cfg.LocksClient.BusyBackoffMaxMs},
		{"locks_client.locks_client_busy_backoff_min_ms", &cfg.LocksClient.BusyBackoffMinMs},
		{"locks_service.locks_service_wait_backstop_ms", &cfg.LocksService.WaitBackstopMs},
		{"locks_service.locks_service_wake_ping_ms", &cfg.LocksService.WakePingMs},
		{"locks_service.locks_service_wake_retry_ms", &cfg.LocksService.WakeRetryMs},
		{"warden_service.conns", &cfg.WardenService.Conns},
		{"warden_service.warden_service_event_queue_size", &cfg.WardenService.EventQueueSize},
		{"quota.quota_storage_percentage", &cfg.Quota.StoragePercentage},
		{"quota.quota_message_percentage", &cfg.Quota.MessagePercentage},
		{"quota.quota_warning_exec_timeout", &cfg.Quota.WarningExecTimeout},
		{"fts.fts_max_conns", &cfg.FTS.MaxConns},
		{"fts.fts_dial_timeout", &cfg.FTS.DialTimeoutSeconds},
		{"fts.fts_prefetch_depth", &cfg.FTS.PrefetchDepth},
		{"fts.fts_index_workers", &cfg.FTS.IndexWorkers},
		{"fts.fts_commit_limit", &cfg.FTS.CommitLimit},
		{"fts.fts_search_timeout", &cfg.FTS.SearchTimeoutSecs},
		{"fts.fts_decoder_timeout_secs", &cfg.FTS.DecoderTimeoutSecs},
		{"fts.fts_decoder_max_attempts", &cfg.FTS.DecoderMaxAttempts},
		{"fts.fts_flatcurve_commit_limit", &cfg.FTS.FlatcurveCommitLimit},
		{"fts.language_tokenizer_generic_token_maxlen", &cfg.FTS.LanguageTokenMaxLen},
		{"fts.language_tokenizer_address_token_maxlen", &cfg.FTS.LanguageAddressMaxLen},
		{"backend_register.register_interval", &cfg.BackendRegister.RegisterInterval},
		{"backend_register.readiness_touch_interval", &cfg.BackendRegister.ReadinessTouchInterval},
		{"backend_register.readiness_stale_after", &cfg.BackendRegister.ReadinessStaleAfter},
		{"backend_register.reconnect_backoff_min_ms", &cfg.BackendRegister.ReconnectBackoffMinMs},
		{"backend_register.reconnect_backoff_max_ms", &cfg.BackendRegister.ReconnectBackoffMaxMs},
		{"backend_register.dial_timeout_ms", &cfg.BackendRegister.DialTimeoutMs},
		{"backend_register.backoff_reset_intervals", &cfg.BackendRegister.BackoffResetIntervals},
		{"backend_register.leave_flush_ms", &cfg.BackendRegister.LeaveFlushMs},
		{"telemetry.liveness_watchdog.liveness_watchdog_interval_seconds", &cfg.Telemetry.LivenessWatchdog.IntervalSeconds},
		{"telemetry.liveness_watchdog.liveness_watchdog_timeout_seconds", &cfg.Telemetry.LivenessWatchdog.TimeoutSeconds},
		{"telemetry.liveness_watchdog.liveness_watchdog_failure_threshold", &cfg.Telemetry.LivenessWatchdog.FailureThreshold},
	}
}

// pop3MinIdleTimeout is RFC 1939 §3's floor for the autologout timer, seconds.
const pop3MinIdleTimeout = 600

// checkNumbers refuses a negative value everywhere, and 0 where nothing can be
// turned off.
func checkNumbers(cfg *Config) error {
	for _, k := range offKeys(cfg) {
		if *k.v < 0 {
			return fmt.Errorf("config: %s: %d is negative; 0 turns it off", k.path, *k.v)
		}
	}
	for _, k := range requiredKeys(cfg) {
		if *k.v <= 0 {
			return fmt.Errorf("config: %s: %d; it must be positive (leave it out for the default)", k.path, *k.v)
		}
	}
	if t := cfg.Protocol.POP3.IdleTimeout; t < pop3MinIdleTimeout {
		return fmt.Errorf("config: protocol.pop3.pop3_idle_timeout %d must be at least %d: RFC 1939 §3 sets the autologout timer to at least 10 minutes", t, pop3MinIdleTimeout)
	}
	if err := checkFTSWaits(cfg); err != nil {
		return err
	}
	if err := checkLockTimes(cfg); err != nil {
		return err
	}
	if err := checkWardenTimes(cfg); err != nil {
		return err
	}
	if err := checkJMAPLoginTimes(cfg); err != nil {
		return err
	}
	if err := checkLoginResume(cfg); err != nil {
		return err
	}
	for path, v := range map[string]float64{"sieve.sieve_spamtest_max_value": cfg.Sieve.SpamMaxValue,
		"sieve.sieve_virustest_max_value": cfg.Sieve.VirusMaxValue} {
		if v <= 0 {
			return fmt.Errorf("config: %s: %g; it must be positive (leave it out for the default)", path, v)
		}
	}
	if n := cfg.Threading.ThreadingMaxThread; n > MaxThreadMembers {
		return fmt.Errorf("config: threading.threading_max_thread: %d is more than one stored conversation holds (%d)", n, MaxThreadMembers)
	}
	if l, v := cfg.Auth.Cache.BackendLookupTimeout, cfg.AuthClient.VerifyTimeout; l >= v {
		return fmt.Errorf("config: auth.cache.backend_lookup_timeout: %d must stay below auth_client.auth_client_verify_timeout %d", l, v)
	}
	if a, idle := cfg.AuthClient.PoolProbeAfterSecs, cfg.AuthClient.PoolIdleTimeoutSecs; idle > 0 && a >= idle {
		return fmt.Errorf("config: auth_client.auth_client_pool_probe_after: %d must stay below auth_client_pool_idle_timeout %d", a, idle)
	}
	for _, b := range []struct {
		name     string
		min, max int
	}{
		{"reconnect", cfg.AuthClient.ReconnectBackoffMinMs, cfg.AuthClient.ReconnectBackoffMaxMs},
		{"startup", cfg.AuthClient.StartupBackoffMinMs, cfg.AuthClient.StartupBackoffMaxMs},
	} {
		if b.min > b.max {
			return fmt.Errorf("config: auth_client.auth_client_%s_backoff_min_ms: %d is above auth_client_%s_backoff_max_ms %d", b.name, b.min, b.name, b.max)
		}
	}
	if v := cfg.Login.CompressMemoryShare; v <= 0 || v > 1 {
		return fmt.Errorf("config: login.compress_memory_share: %g; it must be above 0 and at most 1", v)
	}
	if l := cfg.Login; l.DirectorReconnectBackoffMin > l.DirectorReconnectBackoffMax {
		return fmt.Errorf("config: login.director_reconnect_backoff_min: %d is above director_reconnect_backoff_max %d", l.DirectorReconnectBackoffMin, l.DirectorReconnectBackoffMax)
	}
	if d := cfg.DirectorService; d.PeerReconnectBackoffMin > d.PeerReconnectBackoffMax {
		return fmt.Errorf("config: director_service.peer_reconnect_backoff_min: %d is above peer_reconnect_backoff_max %d", d.PeerReconnectBackoffMin, d.PeerReconnectBackoffMax)
	}
	if v := cfg.DirectorService.BackendDefaultVhosts; v > 100 {
		return fmt.Errorf("config: director_service.backend_default_vhosts: %d is above the ring's most, 100", v)
	}
	if d := cfg.DirectorService; d.PeerQuitWriteDeadline > d.PeerWriteDeadline {
		return fmt.Errorf("config: director_service.peer_quit_write_deadline: %d is above peer_write_deadline %d", d.PeerQuitWriteDeadline, d.PeerWriteDeadline)
	}
	if w := cfg.Telemetry.LivenessWatchdog; w.TimeoutSeconds >= w.IntervalSeconds {
		return fmt.Errorf("config: telemetry.liveness_watchdog: timeout %d must stay below interval %d", w.TimeoutSeconds, w.IntervalSeconds)
	}
	for i, w := range cfg.Quota.Warnings {
		if w.Percentage <= 0 {
			return fmt.Errorf("config: quota.quota_warnings[%d].quota_warning_percentage: %d; it must be positive", i, w.Percentage)
		}
	}
	for i, e := range cfg.Auth.OAuth2 {
		if e.HTTPTimeoutMs <= 0 {
			return fmt.Errorf("config: auth.oauth2[%d].oauth2_http_timeout_ms: %d; it must be positive", i, e.HTTPTimeoutMs)
		}
		if e.JWKSUnknownKIDIntervalSeconds < 0 {
			return fmt.Errorf("config: auth.oauth2[%d].oauth2_jwks_unknown_kid_interval_seconds: %d is negative; 0 turns it off", i, e.JWKSUnknownKIDIntervalSeconds)
		}
		if e.TokenExpireGraceSeconds < 0 {
			return fmt.Errorf("config: auth.oauth2[%d].oauth2_token_expire_grace_seconds: %d is negative; 0 turns it off", i, e.TokenExpireGraceSeconds)
		}
	}
	for _, list := range []struct {
		path    string
		entries []PassdbEntry
	}{{"auth.passdb", cfg.Auth.Passdb}, {"auth.master_users.masterdb", cfg.Auth.MasterUsers.Masterdb}} {
		for i, e := range list.entries {
			for name, v := range map[string]*int{"max_open_conns": e.MaxOpenConns, "max_idle_conns": e.MaxIdleConns,
				"conn_max_lifetime": e.ConnMaxLifetime, "conn_max_idle_time": e.ConnMaxIdleTime} {
				if v != nil && *v < 0 {
					return fmt.Errorf("config: %s[%d].%s: %d is negative; 0 lifts the limit", list.path, i, name, *v)
				}
			}
		}
	}
	for _, name := range UserIPProtocols {
		if v := cfg.Protocol.userIPOverride(name); v != nil && *v < 0 {
			return fmt.Errorf("config: protocol.%s.mail_max_userip_connections: %d is negative; 0 lifts the limit", name, *v)
		}
	}
	// A grace that does not parse used to be no grace at all, in silence.
	if _, _, err := quota.ParseGrace(cfg.Quota.Grace); err != nil {
		return fmt.Errorf("config: quota.quota_storage_grace: %v", err)
	}
	// No size means no rotation by size, which an mdbox has no use for.
	for path, raw := range map[string]string{"storage.mdbox_rotate_size": cfg.Storage.MdboxRotateSize,
		"fts.fts_detection_sample_bytes": cfg.FTS.DetectionSampleBytesRaw} {
		if quota.ParseSize(raw) <= 0 {
			return fmt.Errorf("config: %s: %q is not a size (leave it out for the default)", path, raw)
		}
	}
	return nil
}

// listEntryDefaults gives a list entry's numeric field its default when the
// entry leaves the key out; Defaults() cannot, since the entries come from the file.
func listEntryDefaults(k *koanf.Koanf, cfg *Config) {
	has := func(list string, i int, keys ...string) bool {
		entries, _ := k.Get(list).([]any)
		if i >= len(entries) {
			return false
		}
		m, _ := entries[i].(map[string]any)
		for _, key := range keys {
			if _, ok := m[key]; ok {
				return true
			}
		}
		return false
	}
	for i := range cfg.Auth.OAuth2 {
		e := &cfg.Auth.OAuth2[i]
		if !has("auth.oauth2", i, "oauth2_http_timeout_ms", "http_timeout_ms") {
			e.HTTPTimeoutMs = 5000
		}
		if !has("auth.oauth2", i, "oauth2_token_expire_grace_seconds", "token_expire_grace_seconds") {
			e.TokenExpireGraceSeconds = 60
		}
		if !has("auth.oauth2", i, "oauth2_jwks_unknown_kid_interval_seconds") {
			e.JWKSUnknownKIDIntervalSeconds = 300
		}
	}
	for i := range cfg.Quota.Warnings {
		if !has("quota.quota_warnings", i, "quota_warning_percentage") {
			cfg.Quota.Warnings[i].Percentage = 100
		}
	}
	// The namespace owning INBOX takes the default set; a personal view (a
	// virtual namespace) is not a store and takes nothing.
	if i := mailbox.PrimaryPersonalIndex(NamespaceShapes(cfg.Namespaces)); i >= 0 && !has("namespaces", i, "mailboxes") {
		cfg.Namespaces[i].Mailboxes = map[string]NamespaceMailboxConfig{}
		for name, mb := range mailbox.DefaultMailboxes() {
			cfg.Namespaces[i].Mailboxes[name] = NamespaceMailboxConfig{Auto: mb.Auto, SpecialUse: mb.SpecialUse}
		}
	}
	for i := range cfg.DirectorService.MailServers {
		if !has("director_service.mail_servers", i, "vhosts") {
			cfg.DirectorService.MailServers[i].Vhosts = 100
		}
	}
}

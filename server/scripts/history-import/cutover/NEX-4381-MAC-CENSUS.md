# NEX-4381 Mac LaunchAgent census (2026-12-24)

Read-only snapshot of every plist in `~/Library/LaunchAgents` and `/Library/LaunchAgents`. Referenced wrapper files were scanned for direct Multica CLI/API calls and original-container access. Command arguments and environment values are omitted. `crontab -l` has one additional job, recorded in RUNBOOK.

| Plist | Label | Trigger | Transition class |
|---|---|---|---|
| `com.ahnlab.astxagent.plist` | `com.astx.firewall.Agent` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `com.dreamsecurity.MagicLine4NX.plist` | `com.dreamsecurity.MagicLine4NX` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `com.raon.agent.touchen.nxkey.plist` | `com.raon.agent.touchen.nxkey` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `com.raon.touchen.UserAgent.plist` | `com.raon.touchen.UserAgent` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `com.wizvera.delfino.plist` | `com.wizvera.delfino` (plistlib parser error) | vendor plist | 그대로: `plutil -lint` OK; no Multica/original endpoint reference |
| `com.wizvera.veraport.plist` | `com.wizvera.veraport` (plistlib parser error) | vendor plist | 그대로: `plutil -lint` OK; no Multica/original endpoint reference |
| `at.studio.AsideUpdater.wake.plist` | `at.studio.AsideUpdater.wake` | 3600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `at.studio.asidekeystone.agent.plist` | `UNKNOWN` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `at.studio.asidekeystone.xpcservice.plist` | `UNKNOWN` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.5ets-daily-report.plist` | `co.nexai.5ets-daily-report` | calendar | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-epoch-sync.plist` | `co.nexai.5ets-epoch-sync` | 30s interval | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-healthcheck.plist` | `co.nexai.5ets-healthcheck` | 600s interval | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-history-sync.plist` | `co.nexai.5ets-history-sync` | 900s interval | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-investment-monitor.kr-close.plist` | `co.nexai.5ets-investment-monitor.kr-close` | calendar (5 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-investment-monitor.live.holding-prices.plist` | `co.nexai.5ets-investment-monitor.live.holding-prices` | calendar (1800 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-investment-monitor.live.kr-close.plist` | `co.nexai.5ets-investment-monitor.live.kr-close` | calendar (5 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-investment-monitor.live.poll.plist` | `co.nexai.5ets-investment-monitor.live.poll` | calendar (288 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-investment-monitor.live.us-close.plist` | `co.nexai.5ets-investment-monitor.live.us-close` | calendar (5 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-investment-monitor.poll.plist` | `co.nexai.5ets-investment-monitor.poll` | calendar (288 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-investment-monitor.us-close.plist` | `co.nexai.5ets-investment-monitor.us-close` | calendar (5 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-lift-first-day-limit.plist` | `co.nexai.5ets-lift-first-day-limit` | calendar | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-live-alert-watch.plist` | `co.nexai.5ets-live-alert-watch` | 120s interval | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-live-dashboard-sync.plist` | `co.nexai.5ets-live-dashboard-sync` | 60s interval | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-live-weekly-quant.plist` | `co.nexai.5ets-live-weekly-quant` | calendar | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-persona-sync.plist` | `co.nexai.5ets-persona-sync` | 900s interval | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.5ets-weekly-gates.plist` | `co.nexai.5ets-weekly-gates` | calendar | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.agent-host-install-nex1605.plist` | `co.nexai.agent-host-install-nex1605` | 60s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: agent-host-install-nex1605.sh |
| `co.nexai.agent-host-install-nex4236.plist` | `co.nexai.agent-host-install-nex4236` | 60s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: agent-host-install-nex4236.sh |
| `co.nexai.agent-host-migrate.plist` | `co.nexai.agent-host-migrate` | 60s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: agent-host-migrate.sh |
| `co.nexai.agent-observe-nex3900.plist` | `co.nexai.agent-observe-nex3900` | 300s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: agent-host-observe-nex3900.sh |
| `co.nexai.aido-account-auth.plist` | `co.nexai.aido-account-auth` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.aido-call-401-watchdog.plist` | `co.nexai.aido-call-401-watchdog` | 60s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.aido-candidate.plist` | `co.nexai.aido-candidate` | RunAtLoad/KeepAlive | 전환 중 정지: 원본 backend/daemon |
| `co.nexai.aido-main-backend-deploy.plist` | `co.nexai.aido-main-backend-deploy` | 60s interval | 전환 중 정지: 원본 backend/daemon |
| `co.nexai.aido-package-watch.plist` | `co.nexai.aido-package-watch` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.aido-verified-call-ingress.plist` | `co.nexai.aido-verified-call-ingress` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.assistant-server.plist` | `co.nexai.assistant-server` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.autonomy-tracker.plist` | `co.nexai.autonomy-tracker` | 10800s interval | daemon freeze 순서에서 일시 정지; wrapper: autonomy_tracker.py |
| `co.nexai.boot-health-check.plist` | `co.nexai.boot-health-check` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.ceo-calendar-reminder-mib0923.plist` | `co.nexai.ceo-calendar-reminder-mib0923` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.ceo-gmail-digest-kyounukkim.plist` | `co.nexai.ceo-gmail-digest-kyounukkim` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.ceo-gmail-digest-mib0923.plist` | `co.nexai.ceo-gmail-digest-mib0923` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.ceo-gmail-poll-kyounukkim.plist` | `co.nexai.ceo-gmail-poll-kyounukkim` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.ceo-gmail-poll-mib0923.plist` | `co.nexai.ceo-gmail-poll-mib0923` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.ceo-gmail-token-check.plist` | `co.nexai.ceo-gmail-token-check` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.chain-controller.plist` | `co.nexai.chain-controller` | 60s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: reconcile.py |
| `co.nexai.chat-watchdog.plist` | `co.nexai.chat-watchdog` | 60s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: run-watchdog.sh |
| `co.nexai.claude-5h-guard.plist` | `co.nexai.claude-5h-guard` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.claude-login-expiry-watch.plist` | `co.nexai.claude-login-expiry-watch` | 21600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.claude-weekly-alert.plist` | `co.nexai.claude-weekly-alert` | 1800s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.claude-weekly-guard.plist` | `co.nexai.claude-weekly-guard` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.claudecodeui.plist` | `unparsed vendor plist` | unparsed; see RUNBOOK note | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.codex-auto-reset.plist` | `co.nexai.codex-auto-reset` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.codex-home-offload-guard.plist` | `co.nexai.codex-home-offload-guard` | 1800s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.codex-pace-guard.plist` | `co.nexai.codex-pace-guard` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.codex-weekly-usage-collector.plist` | `co.nexai.codex-weekly-usage-collector` | 280s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.container-log-preservation.plist` | `co.nexai.container-log-preservation` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.dashboard-v2-proxy.plist` | `co.nexai.dashboard-v2-proxy` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.dashboard-v2.plist` | `co.nexai.dashboard-v2` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.disk-guard.plist` | `co.nexai.disk-guard` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.disk-space-alert.plist` | `co.nexai.disk-space-alert` | 900s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.dispatcher-health.plist` | `co.nexai.dispatcher-health` | 7200s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.docker-monthly-update.plist` | `co.nexai.docker-monthly-update` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.domain-expiry-watch.plist` | `co.nexai.domain-expiry-watch` | 21600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.first-call-calendar.plist` | `co.nexai.first-call-calendar` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.governance-compliance.plist` | `co.nexai.governance-compliance` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.governance-snapshot-freshness.plist` | `co.nexai.governance-snapshot-freshness` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.grandmer-reply-watch.plist` | `co.nexai.grandmer-reply-watch` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.idle-filler.plist` | `co.nexai.idle-filler` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.independent-snapshot-supervisor.plist` | `co.nexai.independent-snapshot-supervisor` | 60s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.issue-loop-watchdog.plist` | `co.nexai.issue-loop-watchdog` | 60s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: watchdog.py |
| `co.nexai.job-health-watch.plist` | `co.nexai.job-health-watch` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.jobkorea-reply-watch.plist` | `co.nexai.jobkorea-reply-watch` | calendar (55 entries) | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: jobkorea_reply_watch.py |
| `co.nexai.linux-claude-revert-guard.plist` | `co.nexai.linux-claude-revert-guard` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.mac-health-watch.plist` | `co.nexai.mac-health-watch` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.mem-guard.plist` | `co.nexai.mem-guard` | 1800s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.minute3980.plist` | `co.nexai.minute3980` | calendar (2 entries) | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.model-auto-upgrade.plist` | `co.nexai.model-auto-upgrade` | 3600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.morning-brief.plist` | `co.nexai.morning-brief` | calendar (3 entries) | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.multica-daemon.plist` | `co.nexai.multica-daemon` | RunAtLoad/KeepAlive | 전환 중 정지: 원본 backend/daemon |
| `co.nexai.multica-log-rotate.plist` | `co.nexai.multica-log-rotate` | calendar | 전환 중 정지: 원본 backend/daemon |
| `co.nexai.multica-nex4332-selfhost.plist` | `co.nexai.multica-nex4332-selfhost` | RunAtLoad/KeepAlive | 그대로: 별도 profile/QA/기억 복제 |
| `co.nexai.nex1434-notify.plist` | `co.nexai.nex1434-notify` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nex1446-ey-followup.plist` | `co.nexai.nex1446-ey-followup` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nex1499-unlock-watch.plist` | `co.nexai.nex1499-unlock-watch` | 60s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: nex1499-unlock-watch.sh |
| `co.nexai.nex1501-daily-function-check.plist` | `co.nexai.nex1501-daily-function-check` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nex1587-t5-copy.plist` | `co.nexai.nex1587-t5-copy` | calendar (4 entries) | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nex1598-daily-collect.plist` | `co.nexai.nex1598-daily-collect` | calendar (2 entries) | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nex1848-20261124.plist` | `co.nexai.nex1848-20261124` | calendar | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: cutover.py |
| `co.nexai.nex1848-20261125.plist` | `co.nexai.nex1848-20261125` | calendar | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: cutover.py |
| `co.nexai.nex1848-daemon-cutover.plist` | `co.nexai.nex1848-daemon-cutover` | calendar | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: nex1848-daemon-cutover.py |
| `co.nexai.nex1848-supervisor.plist` | `co.nexai.nex1848-supervisor` | 60s interval | daemon freeze 순서에서 일시 정지; wrapper: nex1848-supervisor.py |
| `co.nexai.nex1979-qa-shadow-sink.plist` | `co.nexai.nex1979-qa-shadow-sink` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nex2043-pilot.plist` | `co.nexai.nex2043-pilot` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nex2655-kr-rebalance-check.plist` | `co.nexai.nex2655-kr-rebalance-check` | calendar | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.nex2715-intraday-sampler.plist` | `co.nexai.nex2715-intraday-sampler` | RunAtLoad/KeepAlive | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.nex3646-zonguru-check.plist` | `co.nexai.nex3646-zonguru-check` | 3600s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: check.sh |
| `co.nexai.nex4220-shadow.plist` | `co.nexai.nex4220-shadow` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.nexai-daemon.plist` | `co.nexai.nexai-daemon` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.offload-t5.plist` | `co.nexai.offload-t5` | 21600s interval | 전환 중 정지; 새 server profile 확인 후 재개 |
| `co.nexai.outcome-report.plist` | `co.nexai.outcome-report` | calendar (1 entries) | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.p10-public-monitor.plist` | `co.nexai.p10-public-monitor` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.phone-adb-keepalive.plist` | `co.nexai.phone-adb-keepalive` | 120s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.phone-portrait-guard.plist` | `co.nexai.phone-portrait-guard` | 120s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.queue-dispatcher.plist` | `co.nexai.queue-dispatcher` | 3600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.quota-guard.plist` | `co.nexai.quota-guard` | 1800s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.release-notify.plist` | `co.nexai.release-notify` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.reply-watch-health.plist` | `co.nexai.reply-watch-health` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.reply-watch.plist` | `co.nexai.reply-watch` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.resource-preflight.plist` | `co.nexai.resource-preflight` | 3600s interval | daemon freeze 순서에서 일시 정지; wrapper: resource_preflight.py |
| `co.nexai.revert-claude-burst.plist` | `co.nexai.revert-claude-burst` | calendar | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: revert_claude_burst_20261127.sh |
| `co.nexai.review-dispatcher.plist` | `co.nexai.review-dispatcher` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.runtime-exec-health.plist` | `co.nexai.runtime-exec-health` | 600s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: runtime_exec_health.sh |
| `co.nexai.service-recovery.plist` | `co.nexai.service-recovery` | 60s interval | daemon freeze 순서에서 일시 정지; wrapper: nex1654_service_watchdog.py |
| `co.nexai.shadow-baseline-exporter.plist` | `co.nexai.shadow-baseline-exporter` | RunAtLoad/KeepAlive | 그대로: 별도 profile/QA/기억 복제; wrapper: baseline_exporter.py, shadow.sqlite3 |
| `co.nexai.shadow-ops-dashboard.plist` | `co.nexai.shadow-ops-dashboard` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.shadow-ops-exporter.plist` | `co.nexai.shadow-ops-exporter` | RunAtLoad/KeepAlive | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: exporter.py |
| `co.nexai.speed-log.plist` | `co.nexai.speed-log` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.stall-watch.plist` | `co.nexai.stall-watch` | 3600s interval | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: stall_watch.sh |
| `co.nexai.storage-lifecycle.plist` | `co.nexai.storage-lifecycle` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.sync-claude.plist` | `co.nexai.sync-claude` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.t5-restore.plist` | `co.nexai.t5-restore` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.task-archive-gc.plist` | `co.nexai.task-archive-gc` | calendar | 전환 창 일시 정지; wrapper: task_archive_gc.py |
| `co.nexai.telegram-bot.plist` | `co.nexai.telegram-bot` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.token-gauge-update.plist` | `co.nexai.token-gauge-update` | 280s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.token-tracker.plist` | `co.nexai.token-tracker` | 21600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.trading-bot.plist` | `co.nexai.trading-bot` | RunAtLoad/KeepAlive | 그대로: 5ETS 실계좌/시장 데이터 보호 |
| `co.nexai.trading-log-rotate.plist` | `co.nexai.trading-log-rotate` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.trip-shanghai-reminder.plist` | `co.nexai.trip-shanghai-reminder` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.ub-slot-watch.plist` | `co.nexai.ub-slot-watch` | 600s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.us-session-watch.plist` | `co.nexai.us-session-watch` | calendar (2 entries) | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `co.nexai.workdir-reaper.plist` | `co.nexai.workdir-reaper` | 900s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `com.iu.karen-job-monitor.plist` | `com.iu.karen-job-monitor` | 7200s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `com.nexai.daily-cloud-backup.plist` | `com.nexai.daily-cloud-backup` | calendar | 전환 창 일시 정지; wrapper: nex1587_daily_cloud_backup.sh |
| `com.nexai.memory-pull.plist` | `com.nexai.memory-pull` | 60s interval | 그대로: 별도 profile/QA/기억 복제 |
| `com.nexai.weekly-cloud-backup.plist` | `com.nexai.weekly-cloud-backup` | calendar | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: nex830_weekly_cloud_backup.sh |
| `com.nexai.workbench.plist` | `com.nexai.workbench` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `homebrew.mxcl.postgresql@16.plist` | `homebrew.mxcl.postgresql@16` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `kr.co.iniline.crossex-service.plist` | `kr.co.iniline.crossex-service` | RunAtLoad/KeepAlive | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `kr.nexai.ceo-evening-reminder-20261125.plist` | `kr.nexai.ceo-evening-reminder-20261125` | calendar | 전환 중 일시 정지; 새 server profile 확인 후 재개; wrapper: run.sh |
| `kr.nexai.ey-reminder-20261125.plist` | `kr.nexai.ey-reminder-20261125` | calendar | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `kr.nexai.naverworks-poll.plist` | `kr.nexai.naverworks-poll` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `local.nexai.nex2965-content-shadow.plist` | `local.nexai.nex2965-content-shadow` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |
| `local.nexai.nex2998-content-shadow.plist` | `local.nexai.nex2998-content-shadow` | 300s interval | 그대로: 직접 원본 endpoint/CLI 호출 없음 |

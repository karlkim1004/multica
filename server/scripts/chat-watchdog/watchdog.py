#!/usr/bin/env python3
"""NEX-1561: CLI-only chat observation; fail closed on ambiguous process identity."""
import argparse, datetime as dt, fcntl, json, logging, os, pathlib, re, signal, subprocess, sys, time, uuid, shutil
from http.client import IncompleteRead
from logging.handlers import RotatingFileHandler
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import Request, HTTPRedirectHandler, build_opener
BASE = pathlib.Path('/Users/macmini16g256ssd/nexai')
AGENT = 'a9b0fb13-bfaf-4cea-a6e4-d27e243ec2b0'
SESSION = '6346dc9b-9894-408b-a241-c4cefd1ecfd1'
CLI = '/Users/macmini16g256ssd/nexai/builds/multica-nex1657-ed179bec/multica'
CLI_PREFIX = [CLI, '--profile', 'aido-candidate']
# NEX-4035/4053: 전체 이력(약 29MB) 대신 경량 스케줄링 스냅샷을 읽는다. 나머지 명령은 기존 CLI 유지.
SNAPSHOT_PREFIX = [os.environ.get('MULTICA_SNAPSHOT_CLI', '/Users/macmini16g256ssd/nexai/builds/multica-nex4037/bin/multica'), '--profile', 'aido-candidate']
def scheduling_tasks(*args):
    snapshot=json.loads(run(SNAPSHOT_PREFIX+['agent','scheduling-tasks',*args,'--output','json']))
    if AGENT not in snapshot['agent_ids'] or not isinstance(snapshot['tasks'],list):
        raise RuntimeError('invalid_task_snapshot')
    return [t for t in snapshot['tasks'] if t['agent_id']==AGENT]
CURRENT_SCAN_ID = None
def log(event, **data):
    print(json.dumps(dict(at=dt.datetime.now(dt.timezone.utc).isoformat(), event=event, **data), ensure_ascii=False), flush=True)
class PrivateRotatingFileHandler(RotatingFileHandler):
    def _open(self):
        fd=os.open(self.baseFilename,os.O_APPEND|os.O_CREAT|os.O_WRONLY,0o600)
        os.fchmod(fd,0o600)
        return os.fdopen(fd,'a',encoding='utf-8')

def preserve_stderr(args, code, stderr, client_call_id, started_at, duration_ms):
    directory=BASE/'state/logs'; directory.mkdir(parents=True, exist_ok=True)
    path=directory/'chat-watchdog-cli-errors.log'
    path.touch(mode=0o600,exist_ok=True); path.chmod(0o600)
    handler=PrivateRotatingFileHandler(path,maxBytes=2*1024*1024,backupCount=5)
    try:
        content=(stderr or '')[-65536:]
        content=re.sub(r'(?i)(bearer\s+|(?:token|password|secret|authorization)\s*[=:]\s*)[^\s,;]+',r'\1[REDACTED]',content)
        record=json.dumps(dict(at=dt.datetime.now(dt.timezone.utc).isoformat(),scan_id=CURRENT_SCAN_ID,client_call_id=client_call_id,request_started_at=started_at,duration_ms=round(duration_ms,3),command_group='multica' if args[0]==CLI else pathlib.Path(args[0]).name,exit_code=code,stderr=content),ensure_ascii=False)
        handler.emit(logging.LogRecord('cli-errors',logging.ERROR,'',0,record,(),None))
    finally:
        handler.close()
        if path.exists(): path.chmod(0o600)
class CommandTimedOut(RuntimeError):
    pass

def run(args, *, timeout=20):
    client_call_id=str(uuid.uuid4())
    started_at=dt.datetime.now(dt.timezone.utc).isoformat()
    started=time.monotonic()
    command_group='multica' if args[0]==CLI else pathlib.Path(args[0]).name
    if args[:len(CLI_PREFIX)+2] == CLI_PREFIX + ['chat', 'messages']:
        operation = 'chat_messages'
    elif args[:len(SNAPSHOT_PREFIX)+2] == SNAPSHOT_PREFIX + ['agent', 'scheduling-tasks']:
        operation = 'scheduling_tasks'
    else:
        operation = command_group
    try:
        kwargs={}
        if command_group=='multica':
            kwargs['env']={**os.environ, 'MULTICA_WATCHDOG_CALL_ID':client_call_id}
        result=subprocess.check_output(args, timeout=timeout, text=True,stderr=subprocess.PIPE, **kwargs)
        if command_group=='multica': log('command_succeeded',operation=operation,scan_id=CURRENT_SCAN_ID,client_call_id=client_call_id,request_started_at=started_at,duration_ms=round((time.monotonic()-started)*1000,3),command_group=command_group)
        return result
    except subprocess.TimeoutExpired as exc:
        duration_ms=(time.monotonic()-started)*1000
        stderr=exc.stderr.decode(errors='replace') if isinstance(exc.stderr,bytes) else exc.stderr
        preserve_stderr(args,124,stderr,client_call_id,started_at,duration_ms)
        log('command_failed',operation=operation,category='timeout',exit_code=124,scan_id=CURRENT_SCAN_ID,client_call_id=client_call_id,request_started_at=started_at,duration_ms=round(duration_ms,3),command_group=command_group)
        raise CommandTimedOut('command timed out') from None
    except subprocess.CalledProcessError as exc:
        duration_ms=(time.monotonic()-started)*1000
        preserve_stderr(args,exc.returncode,exc.stderr,client_call_id,started_at,duration_ms)
        category='server_unavailable' if 'temporarily unavailable' in (exc.stderr or '') else 'connection_failed' if 'Could not connect' in (exc.stderr or '') else 'cli_error'
        log('command_failed',operation=operation,category=category,command_group=command_group,exit_code=exc.returncode,scan_id=CURRENT_SCAN_ID,client_call_id=client_call_id,request_started_at=started_at,duration_ms=round(duration_ms,3))
        if args[:2]==['/usr/bin/python3',str(BASE/'scripts/telegram_send.py')] and 'Connection reset by peer' in (exc.stderr or ''):
            raise ConnectionResetError('telegram connection reset') from None
        raise RuntimeError('command failed; exit_code='+str(exc.returncode)) from None

def read_chat_messages(session):
    args = CLI_PREFIX + ['chat', 'messages', session, '--output', 'json']
    try:
        output = run(args)
    except CommandTimedOut:
        log('chat_messages_retry', scan_id=CURRENT_SCAN_ID, timeout_sec=5)
        output = run(args, timeout=5)
    messages = json.loads(output)
    if not isinstance(messages, list):
        raise ValueError("invalid chat message list")
    return messages

def host_resources():
    sample={}
    try:
        vm=subprocess.check_output(['/usr/bin/vm_stat'],timeout=2,text=True,stderr=subprocess.DEVNULL)
        page_size=int(re.search(r'page size of (\d+) bytes',vm).group(1))
        for key,field in (('Pages free','free_bytes'),('Pages inactive','inactive_bytes'),('Pages speculative','speculative_bytes'),('Pages wired down','wired_bytes')):
            match=re.search(r'^'+re.escape(key)+r':\s+(\d+)',vm,re.M)
            if match: sample[field]=int(match.group(1))*page_size
    except Exception: sample['vm_stat_error']=True
    try:
        swap=subprocess.check_output(['/usr/sbin/sysctl','-n','vm.swapusage'],timeout=2,text=True,stderr=subprocess.DEVNULL)
        for label,key in (('total','swap_total_bytes'),('used','swap_used_bytes'),('free','swap_free_bytes')):
            match=re.search(r'\b'+label+r'\s*=\s*([\d.]+)([KMGT])',swap)
            if match: sample[key]=int(float(match.group(1))*{'K':1024,'M':1024**2,'G':1024**3,'T':1024**4}[match.group(2)])
    except Exception: sample['swap_error']=True
    try: sample['root_free_bytes']=shutil.disk_usage('/').free
    except Exception: sample['disk_error']=True
    return sample
def stamp(s):
    return dt.datetime.fromisoformat(s.replace('Z','+00:00')).timestamp()
class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def watchdog_endpoint():
    base = os.environ["MULTICA_SERVER_URL"].rstrip("/")
    url = urlsplit(base)
    if url.scheme != "https" and not (url.scheme == "http" and url.hostname == "127.0.0.1"):
        raise RuntimeError("watchdog API requires HTTPS")
    return base


def watchdog_request(task_id, message_id, method):
    base = watchdog_endpoint()
    session, task, message = (uuid.UUID(value) for value in (SESSION, task_id, message_id))
    request = Request(
        f"{base}/api/chat/sessions/{session}/watchdog/{task}/{message}",
        headers={"Authorization": "Bearer " + os.environ["MULTICA_TOKEN"],
                 "X-Workspace-ID": os.environ["MULTICA_WORKSPACE_ID"]},
        method=method,
    )
    for attempt in range(3):
        try:
            with build_opener(NoRedirect()).open(request, timeout=5) as response:
                return json.load(response)
        except HTTPError as exc:
            if exc.code not in (429, 500, 502, 503, 504):
                raise RuntimeError("watchdog API rejected request") from None
        except (URLError, TimeoutError, ConnectionError, IncompleteRead):
            pass
        if attempt < 2:
            time.sleep(attempt + 1)
    raise RuntimeError("watchdog API retries exhausted")


def pending_input(task, messages):
    # The API orders the rows by the database timestamp. Its serialized
    # timestamps have second precision, so sorting again can reorder inputs.
    return next((msg for msg in messages
                 if msg.get("role") == "user" and msg.get("task_id") == task["id"]), None)


class AnswerLookupFailed(RuntimeError):
    pass


def stall_age(task, messages, now):
    if task.get("status") != "running":
        return None
    message = pending_input(task, messages)
    if not message:
        return None
    age = now - stamp(message["created_at"])
    if not message.get("id"):  # existing non-chat test issue path
        return age
    if age < 510:
        return age
    try:
        status = watchdog_request(task["id"], message["id"], "GET")["status"]
        if status not in ("pending", "already_answered", "recovered", "ineligible"):
            raise ValueError("unexpected status")
    except (RuntimeError, OSError, ValueError, KeyError, TypeError) as exc:
        raise AnswerLookupFailed("final answer lookup failed") from exc
    return age if status == "pending" else None


def recover_chat(task_id, message_id):
    try:
        result = watchdog_request(task_id, message_id, "POST")
        log("server_chat_recovery", **result)
        if result["status"] in ("recovered", "already_answered"):
            return
        if result["status"] == "ineligible" and result.get("reason") == "followup_pending":
            return
        reason = "ineligible"
    except Exception:
        reason = "api_failure"
    alert_recovery_failure(task_id, reason)


def alert_recovery_failure(task_id, reason):
    log("chat_recovery_unsuccessful", task=task_id, reason=reason)
    try:
        notify("아이유 응답 지연 — 자동 복구를 확인하지 못했습니다. 필요한 경우 메시지를 다시 보내 주세요.")
    except Exception as exc:
        log("notification_failed", task=task_id, error=type(exc).__name__)


DAEMON_LOG = pathlib.Path('/Users/macmini16g256ssd/Library/Logs/multica/daemon-autostart.err')
ACTIVE_WINDOW = 180   # tool call within 3 min = still working, do not kill
HARD_CAP = 2700       # 45 min without a reply = kill even if tools are moving
def session_file_age(task, now):
    """Claude 세션 jsonl은 도구 호출·결과마다 갱신된다. 가장 최근 수정 시각."""
    wd=task.get('work_dir') or ''
    if not wd: return None
    proj=pathlib.Path.home()/'.claude/projects'/re.sub(r'[^A-Za-z0-9]','-',wd)
    try: newest=max((f.stat().st_mtime for f in proj.glob('*.jsonl')), default=None)
    except OSError: return None
    return None if newest is None else now-newest
def last_tool_activity_age(task_id, now):
    """2026-12-15: 답장 없음만 보고 작업 중인 채팅을 죽이던 오탐 방지. daemon 로그의 최근 도구 호출 시각."""
    try:
        with open(DAEMON_LOG,'rb') as f:
            f.seek(0,2); size=f.tell(); f.seek(max(0,size-4_000_000)); tail=f.read().decode('utf-8','ignore').splitlines()
    except OSError: return None
    key='task='+task_id[:8]
    for line in reversed(tail):
        if key in line and ('tool' in line):
            m=re.match(r'(\d\d):(\d\d):(\d\d)\.(\d+)', line)
            if not m: continue
            t=dt.datetime.now().replace(hour=int(m[1]),minute=int(m[2]),second=int(m[3]),microsecond=0).timestamp()
            if t>now+60: t-=86400
            return now-t
    return None
TOOL_RUN_CAP = 900    # 2026-12-18: a single shell tool still running under claude counts as work for up to 15 min
def running_tool_age(task, now):
    """claude 밑에서 지금 실행 중인 셸 도구(zsh/bash)가 있으면 그 경과 초. 없거나 판별 불가면 None."""
    try:
        rows=processes(); root=match(task,rows)
    except Exception: return None
    ages=[]
    for pid in descendants(rows,root)-{root}:
        if pathlib.Path(rows[pid]['comm']).name not in ('zsh','bash','sh'): continue
        try: ages.append(now-time.mktime(time.strptime(rows[pid]['born'],'%a %b %d %H:%M:%S %Y')))
        except ValueError: continue
    return max(ages) if ages else None
def still_working(task, age, now):
    if age is not None and age>=HARD_CAP: return False
    ages=[a for a in (session_file_age(task, now), last_tool_activity_age(task['id'], now)) if a is not None]
    act=min(ages) if ages else None
    if act is not None and act<ACTIVE_WINDOW: return True
    run_age=running_tool_age(task, now)
    if run_age is not None and run_age<TOOL_RUN_CAP:
        log('skip_running_tool',task=task['id'],tool_run_sec=round(run_age,1)); return True
    return False
def overdue(task,messages,now):
    age=stall_age(task,messages,now)
    return age is not None and age>=510 and not still_working(task,age,now)
def processes():
    rows = {}
    for line in run(['/bin/ps','-axo','pid=,ppid=,stat=,lstart=,comm=']).splitlines():
        parts = line.strip().split(None,8)
        p, parent, status = parts[:3]
        rows[int(p)] = dict(parent=int(parent), status=status, born=' '.join(parts[3:8]), comm=parts[8])
    return rows
def descendants(rows, root):
    found = {root}
    while True:
        new = {p for p,r in rows.items() if r['parent'] in found} - found
        if not new: return found
        found |= new
def match(task, rows):
    daemons = [int(p) for p in run(['/usr/bin/pgrep','-af','multica daemon start.*aido-candidate']).split()]
    candidates = []
    for daemon in daemons:
        for pid in descendants(rows,daemon) - {daemon}:
            if pathlib.Path(rows[pid]['comm']).name != 'claude': continue
            try:
                cwd = run(['/usr/sbin/lsof','-a','-p',str(pid),'-d','cwd','-Fn'])
                if 'n'+task['work_dir'] in cwd.splitlines(): candidates.append(pid)
            except subprocess.SubprocessError: pass
    if len(set(candidates)) != 1: raise RuntimeError('process_match_count='+str(len(set(candidates))))
    return candidates[0]
def notify(text):
    cmd=['/usr/bin/python3',str(BASE/'scripts/telegram_send.py'),'--parse-mode','none',text]
    try:
        result=run(cmd)
    except ConnectionResetError:
        log('notification_retry',reason='connection_reset',attempt=2)
        time.sleep(1)
        result=run(cmd)
    log('notification', result=result.strip())
def queued_age(task, messages, now):
    # Confirm the queued task belongs to the monitored conversation.
    times=[stamp(m['created_at']) for m in messages if m.get('role')=='user'
           and m.get('task_id')==task['id'] and m.get('chat_session_id')==SESSION]
    return now-min(times) if times else None

def alert_delay(task, age, reason, state, statepath, now, *, alert_key=None):
    if age is None or age<510: return
    alerts=state.setdefault('delay_alerts',{})
    for key in list(alerts):
        if now-alerts[key]['at']>86400: del alerts[key]
    key=alert_key or task['id']
    previous=alerts.get(key,{})
    stale_pending=previous.get('status')=='pending' and now-previous.get('at',now)>300
    if previous and ((previous['status']!='failed' and not stale_pending) or previous['attempt']>=2):
        return
    entry=dict(at=now,attempt=previous.get('attempt',0)+1,status='pending')
    alerts[key]=entry
    def persist():
        tmp=statepath.with_suffix('.tmp')
        tmp.write_text(json.dumps(state))
        tmp.replace(statepath)
    persist()
    log('delay_warning',task=task['id'],reason=reason,stall_age_sec=round(age,3),attempt=entry['attempt'])
    try:
        notify('아이유 응답 지연 — '+reason+' (종료 조치 없음)')
    except Exception as exc:
        entry['status']='failed'
        log('notification_failed',task=task['id'],error=type(exc).__name__)
    else:
        entry['status']='sent'
    persist()

def safe_alert_delay(*args, **kwargs):
    # Delay warnings must never block the stall recovery path.
    try: alert_delay(*args, **kwargs)
    except Exception as exc: log('delay_alert_error',error=type(exc).__name__)

def persist_state(state, statepath):
    tmp = statepath.with_suffix('.tmp')
    tmp.write_text(json.dumps(state))
    tmp.replace(statepath)


def scan_chat_messages(session, state, statepath, apply):
    try:
        return read_chat_messages(session)
    except (RuntimeError, OSError, ValueError) as exc:
        log("chat_messages_failed", scan_id=CURRENT_SCAN_ID, error=type(exc).__name__)
        if not apply:
            return None
        outage = state.setdefault("chat_messages_outage", {})
        outage["failed_scans"] = min(3, outage.get("failed_scans", 0) + 1)
        persist_state(state, statepath)
        if outage["failed_scans"] == 3 and not outage.get("notified"):
            try:
                notify("아이유 응답 지연 — 메시지 목록 조회 장애로 자동 복구를 보류했습니다.")
            except Exception as notify_error:
                log("notification_failed", error=type(notify_error).__name__)
            else:
                outage["notified"] = True
                persist_state(state, statepath)
        return None


def scan_stall_age(task, messages, now, state, statepath, apply):
    try:
        return stall_age(task, messages, now)
    except AnswerLookupFailed:
        message = pending_input(task, messages)
        log("answer_lookup_failed", scan_id=CURRENT_SCAN_ID, task=task["id"], message=message["id"])
        if apply:
            age = now - stamp(message["created_at"])
            safe_alert_delay(
                task, age, "최종 답변 조회 장애로 자동 복구를 보류했습니다",
                state, statepath, now, alert_key=f"answer_lookup:{message['id']}",
            )
        return None


def same(rows, pid, identity):
    return pid in rows and all(rows[pid][k] == identity[k] for k in ('born','comm'))
def terminate(root, rows):
    tree = {p:rows[p] for p in descendants(rows,root)}
    log('process_tree', root=root, processes=tree)
    stopped = set()
    try:
        # Freeze every observed member, then re-enumerate while parents cannot spawn.
        for iteration in range(5):
            for pid, identity in list(tree.items()):
                if pid not in stopped and same(processes(),pid,identity):

                    try: os.kill(pid,signal.SIGSTOP); stopped.add(pid)
                    except ProcessLookupError: pass
            latest = processes()
            extra = descendants(latest,root) - set(tree) if root in latest else set()
            if not extra: break
            tree.update({p:latest[p] for p in extra})
        else: raise RuntimeError('process tree did not stabilize')
        for pid, identity in tree.items():
            if same(processes(),pid,identity):
                try: os.kill(pid,signal.SIGTERM)
                except ProcessLookupError: pass
    finally:
        for pid in stopped:
            if same(processes(),pid,tree[pid]):
                try: os.kill(pid,signal.SIGCONT)
                except ProcessLookupError: pass
    deadline = time.monotonic()+30
    remaining=[]
    while time.monotonic()<deadline:
        live=processes()
        remaining=[p for p,i in tree.items() if same(live,p,i) and 'Z' not in live[p]['status']]
        if not remaining: break
        time.sleep(1)
    for pid in remaining:
        if same(processes(),pid,tree[pid]):
            try: os.kill(pid,signal.SIGKILL)
            except ProcessLookupError: pass
    time.sleep(0.2)
    live=processes()
    survivors=[p for p,i in tree.items() if same(live,p,i) and 'Z' not in live[p]['status']]
    log('termination_result', root=root, term_count=len(tree), kill_pids=remaining, survivors=survivors)
    if survivors: raise RuntimeError('processes survived termination')
def main():
    ap=argparse.ArgumentParser(); ap.add_argument('--apply',action='store_true'); ap.add_argument('--replay'); ap.add_argument('--kind',choices=['chat','direct'],default='chat'); ap.add_argument('--test-issue'); args=ap.parse_args()
    if args.apply and args.kind == 'chat':
        for key in ('MULTICA_SERVER_URL', 'MULTICA_WORKSPACE_ID', 'MULTICA_TOKEN'):
            if not os.environ.get(key):
                ap.error(f'{key} is required for watchdog recovery')
    if args.kind=='direct' and not args.test_issue: ap.error('--kind direct requires --test-issue')
    session = SESSION if args.kind=='chat' else 'test-issue:'+args.test_issue
    if args.replay:
        data=json.loads(pathlib.Path(args.replay).read_text()); detected=[t['id'] for t in data['tasks'] if overdue(t,data['messages'],data['now'])]; log('replay',detected=detected); return
    statepath=BASE/'state/chat-watchdog.json'
    with open(str(statepath)+'.lock','w') as lock:
        try: fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        except BlockingIOError:
            log('lock_busy'); return
        state=json.loads(statepath.read_text()) if statepath.exists() else {}
        global CURRENT_SCAN_ID
        scan_id=str(uuid.uuid4())
        CURRENT_SCAN_ID=scan_id
        log('host_resources',scan_id=scan_id,**host_resources())
        tasks=scheduling_tasks()
        candidates=[t for t in tasks if t.get('status')=='running' and ((args.kind=='chat' and t.get('kind')=='chat' and t.get('chat_session_id')==SESSION) or (args.kind=='direct' and t.get('kind')=='direct' and t.get('issue_id')==args.test_issue))]
        queued=[t for t in tasks if args.kind=='chat' and t.get('kind')=='chat'
                and t.get('status') in ('queued','dispatched','waiting_local_directory') and t.get('created_at')
                and time.time()-stamp(t['created_at'])>=510 and t.get('chat_session_id') in (None,SESSION)]
        read_messages = args.kind == 'chat' and bool(candidates or queued)
        if read_messages:
            messages = scan_chat_messages(session, state, statepath, args.apply)
            if messages is None:
                return
        else:
            messages = [dict(role='user', task_id=t['id'], created_at=t['started_at']) for t in candidates]
        now=time.time()
        if args.apply:
            for task in queued:
                try: qage=queued_age(task,messages,now)
                except Exception as exc:
                    log('delay_alert_error',error=type(exc).__name__); continue
                safe_alert_delay(task,qage,'배정 대기',state,statepath,now)
        for task in candidates:
            age=scan_stall_age(task,messages,now,state,statepath,args.apply)
            if age is None or age<510: continue
            if still_working(task,age,now):
                if args.apply and args.kind=='chat':
                    safe_alert_delay(task,age,'도구 실행 중',state,statepath,now)
                log('skip_active_tools',task=task['id'],stall_age_sec=round(age,3),tool_age_sec=round(session_file_age(task,now) or -1,1)); continue
            log('stall_candidate',task=task['id'],session=session,stall_age_sec=round(age,3),over_threshold=True,apply=args.apply)
            rows=processes(); root=match(task,rows)
            log('detected',task=task['id'],session=session,root=root,stall_age_sec=round(time.time()-(now-age),3),apply=args.apply)
            if not args.apply: continue
            task_id = task['id']
            task_state = state.setdefault(session, {})
            if 'recovered_at' in task_state:
                # Legacy sessions carried the cooldown for one recorded task.
                legacy = task_state
                legacy_task = legacy.get('task')
                task_state = {legacy_task: legacy} if legacy_task else {}
                state[session] = task_state
            previous = task_state.get(task_id, {})
            if now-previous.get('recovered_at',0)<1800:
                if not previous.get('repeat_alerted'):
                    names=sorted({rows[p]['comm'] for p in descendants(rows,root)})
                    notify(('[NEX-1561 테스트] ' if args.kind=='direct' else '')+'아이유 반복 멈춤 — 원인 후보: '+', '.join(names))
                    previous['repeat_alerted']=True
            else:
                fresh_tasks=scheduling_tasks('--task-id', task['id'])
                fresh=next((t for t in fresh_tasks if t['id']==task['id'] and t['status']=='running'),None)
                fresh_messages = scan_chat_messages(session, state, statepath, True) if read_messages else messages
                if fresh_messages is None:
                    return
                original = pending_input(task, messages) if args.kind == 'chat' else None
                current = pending_input(task, fresh_messages) if args.kind == 'chat' else None
                if args.kind == 'chat' and (not current or not original or current['id'] != original['id']):
                    log('recovery_aborted_stale',task=task_id); continue
                checked_at = time.time()
                fresh_age = scan_stall_age(fresh, fresh_messages, checked_at, state, statepath, True) if fresh else None
                if fresh_age is None or fresh_age < 510 or still_working(fresh, fresh_age, checked_at):
                    log('recovery_aborted_stale',task=task_id); continue
                fresh_rows=processes()
                if not same(fresh_rows,root,rows[root]) or match(fresh,fresh_rows)!=root:
                    log('recovery_aborted_stale',task=task_id); continue
                # Persist cooldown before attempting termination.
                previous=dict(recovered_at=now,repeat_alerted=False,task=task_id)
                task_state[task_id] = previous
                tmp=statepath.with_suffix('.tmp'); tmp.write_text(json.dumps(state)); tmp.replace(statepath)
                try:
                    terminate(root,fresh_rows)
                    try: notify(('[NEX-1561 테스트] ' if args.kind=='direct' else '')+'아이유 응답 지연 — 복구 중')
                    except Exception as exc: log('notification_failed', error=type(exc).__name__)
                    for attempt in range(4):
                        after=scheduling_tasks('--task-id', task['id'])
                        status=next((t['status'] for t in after if t['id']==task['id']),'missing')
                        if status != 'running': break
                        if attempt < 3: time.sleep(5)
                except Exception:
                    if args.kind != 'chat':
                        raise
                    alert_recovery_failure(task_id, "terminal_state_unconfirmed")
                    continue
                log('task_after_termination',task=task['id'],status=status,success=status in ('cancelled','failed','completed'))
                if args.kind == 'chat':
                    if status in ('cancelled', 'failed', 'completed'):
                        recover_chat(task_id, original["id"])
                    else:
                        alert_recovery_failure(task_id, "terminal_state_unconfirmed")
            task_state[task_id] = previous
            tmp=statepath.with_suffix('.tmp'); tmp.write_text(json.dumps(state)); tmp.replace(statepath)
        if read_messages and args.apply and state.pop("chat_messages_outage", None) is not None:
            persist_state(state, statepath)
        log('scan',scan_id=scan_id,running_chats=len(candidates),apply=args.apply)
if __name__=='__main__':
    try: main()
    except Exception as exc:
        log('error',error=type(exc).__name__,detail=str(exc) if not 'http' in str(exc).lower() else 'request failed'); sys.exit(1)

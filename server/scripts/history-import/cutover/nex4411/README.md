# NEX-4411 self-host recovery

This directory contains the persistent replacement for the transient nex4078-pilot systemd unit and a Mac-side monitor. The files do not start either component by themselves.

## Runner hook

Install these files under /home/admin/nex4411/ on nexai-server-1 before the cutover. Keep the existing transient daemon in place until the runner has drained work and stopped it. In NEX-4405 do_daemons_on, start the pilot with the existing pilot_on() path, then call:

    /home/admin/nex4411/pilot_unit.sh apply

Do not apply the persistent unit before the runner's open step: the old target is still the source until then. check and rollback are available for controlled operator use. All three commands refuse to replace/stop a daemon while its reported active task count is nonzero. The existing pilot_on() path remains the pre-open undo path.

## Mac monitor

Copy healthwatch.py and healthwatch.plist to the paths in the plist and fill healthwatch.json from the sample. Production delivery uses the existing Telegram settings file via telegram_env_file (normal audible notification), or an external webhook via notify_url; optional webhook header credentials are read from an environment variable and never printed. notify_file is for isolated verification only and must not be present in the production config. Keep the plist out of ~/Library/LaunchAgents until the cutover is approved.

Enable:

    launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/co.nexai.nex4411-healthwatch.plist

Disable:

    launchctl bootout gui/$(id -u)/co.nexai.nex4411-healthwatch

The monitor checks the target backend readiness URL, PostgreSQL readiness over SSH, the daemon systemd unit, and the public HTTPS screen once per minute. It emits one alert for each newly failing check and stays quiet while the same incident remains active. It clears the incident state on recovery without sending a recovery alert.

## Evidence and limit

The unit definition matches the currently observed daemon ID, device, profile, task limit, binary path, working directory, and locale; it adds restart-on-failure and boot enablement. The database container and endpoint must be rechecked on the cutover day against the active production.json. No service should be restarted or enabled before the runner's drain/open gates.

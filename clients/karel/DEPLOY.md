# Installing robot telemetry

This puts EM Hub telemetry on a FANUC robot. It runs from a laptop on the plant
network; the only pendant work is starting two client tags the first time, and
a power cycle does that instead.

## You need

- A laptop on the plant network with Python 3.8 or newer (`python --version`).
- This folder (`clients/karel` of the equipment-monitor repo).
- The robot's IP address. The robot needs the **R648 User Socket Messaging**
  and **R632 KAREL** options; the script checks.

## Install one robot

1. Double-click `deploy.py` (or run `python deploy.py` in this folder).
2. Type the robot's IP address. If `robots.csv` lists it, the script shows its
   line / station / name; if not, it asks for them (e.g. `MOD1`, `ST13000B`,
   `RB01` -- the name must match the robot's PLC equipment module).
3. Press Enter to install (or `c` to only check it), then `y` to confirm.
4. Read the lines it prints: `OK`, `WARN` (works, but read it), or `FAIL` (the
   robot was left as it was, with what to do).
5. The first time, it says **client tags C3/C4 are not started** and waits. On
   the pendant: MENU > SETUP > Host Comm > [SHOW] Clients > select C3 >
   [ACTION] DEFINE, then [ACTION] START; the same for C4. Press Enter on the
   laptop and it carries on. (Or type `q` and cycle power on the robot later:
   the tags and the telemetry start themselves at power-up.)
6. The last line is the robot's page on the hub, e.g.
   `http://10.200.2.7:8062/robot/MOD1/ST13000B/RB01`. It shows **unconfirmed**
   until someone presses **Confirm robot** there.

Everything it prints also goes to `deploy.log`.

## Install many robots

Fill in the `robot` column of `robots.csv` with each robot's IP (rows without
one are skipped), then:

```
python deploy.py install --csv robots.csv
```

It asks before changing each robot (`--yes` to not ask). A robot listed in
`robots.csv` can also be done alone with just its IP:

```
python deploy.py install --robot 10.200.2.51
```

and one that is not listed with its identity:

```
python deploy.py install --robot 10.200.2.51 --line MOD1 --station ST13000B --name RB01
```

## Other commands

| Command | What it does |
|---|---|
| `python deploy.py status --csv robots.csv` | Version, running or not, settings, tags, and whether the hub sees it. Changes nothing. |
| `python deploy.py install ... --dry-run` | Shows every change it would make, makes none. |
| `python deploy.py stop --robot <IP>` | Stops the telemetry (both tasks). |
| `python deploy.py start --robot <IP>` | Starts it again. |

To update to a new version, run the same `install`: it stops the old one, loads
the new one and keeps the settings. A robot still on version 2.0 (settings in
DRAM) is reloaded clean, settings set again, by itself; `--clean` forces that.
Version 2.0 cannot be stopped over the network: the script asks for its stop
flag (F[100]) to be set ON on the pendant once, and waits.

## What it changes on the robot

- Loads three programs: `EMTELEM` (the telemetry), `EMTLOG` (reads LOGBOOK.LS
  and program listings) and `EMSTART` (starts them). None moves the robot.
- Sets EMTELEM's settings: line, station, name, the hub's address and port,
  and which two client tags to use. Only values that differ are written.
- Sets up client tags **C3** and **C4** (Socket Messaging to the hub) and makes
  them start at power-up. A tag already used by something else is never
  touched; pick others with `--tags 5,6` (or the `tags` column).
- Sets the power-up program to `EMSTART` **only if none is set**. If the cell
  already has one, the script says so: add `CALL EMSTART` to that program.

## When it says FAIL

| Message | What to do |
|---|---|
| FTP ... failed | Check the IP and that the laptop can reach the robot. |
| no answer from the robot's web server | SETUP > Host Comm > HTTP: the web server must be on. |
| web server locks KCL | SETUP > Host Comm > HTTP: set KCL to unlocked. |
| did not run EMSTART over the web | SETUP > Host Comm > HTTP: KAREL programs must be allowed. |
| no build for software V... | That software series is not built yet: tell controls (build.py). |
| client tag C3 is in use | Run again with `--tags 5,6` (any two free tags). |
| EMTELEM did not stop | Set the stop flag the message names ON, or cycle power, and run again. |
| EMTELEM or EMTLOG is paused | With the cell stopped: FCTN > ABORT ALL (or cycle power), and run again. |
| ... is the program selected on the pendant | On the pendant, SELECT any other program, and run again. |
| could not delete ... | Run `deploy.py stop`, or cycle power, and run again. |
| hub has not seen it | Tags started? Hub address right? The robot must reach the hub on port 15021. |

## For controls engineers

- Source: `EMTELEM.KL`, `EMTLOG.KL`, `EMSTART.KL`. After a change run
  `python build.py` (needs WinOLPC ktrans): it builds `build/V9.40` (any V9.x
  controller, the CELL robots included) and `build/V8.30` (older R-30iB) and records
  ktrans's checksums in `build/manifest.json`; `deploy.py` checks the
  controller reports the same checksums after a load. Commit `build/`.
- The remote stop is `SET VAR [EMTELEM]cfg_stop = TRUE` through the web KCL,
  which refuses RUN and ABORT; EMSTART exists for the same reason
  (`http://<robot>/KAREL/EMSTART`).
- Design and wire protocol: `ROBOT_TELEMETRY.md`.

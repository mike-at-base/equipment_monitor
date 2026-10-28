# s7online — go online with an S7-1500 from Linux

A small tool for working with a Siemens S7-1500 from any Linux box: live tag
values, writing tags, RUN/STOP, and **upload / download** of the CPU.

- **One file, no dependencies.** `s7online.py` uses only the Python 3.8+
  standard library. Copy it to a laptop, an edge PC or a Raspberry Pi and run it.
  No pip, no venv.
- **Nothing to install on the PLC.** It talks to the CPU's built-in web server
  through the S7-1500 **Web API** (JSON-RPC over HTTPS), the same interface
  Siemens' own [Python](https://github.com/siemens/python-simatic-s7-webserver-api)
  and [.NET](https://github.com/siemens/simatic-s7-webserver-api) clients use.
- **CLI and browser UI.** Use the commands for scripts, or `ui` for a page with
  a program tree, a watch table and upload/download buttons.

| You want to | Command |
|---|---|
| See CPU, firmware, mode, your rights | `info` |
| Browse the program (DBs, structs, arrays) | `browse ['"DB".member']` |
| Read tags once | `read TAG...` |
| Watch live values in the terminal | `watch TAG... [-i 0.5]` |
| Write a tag | `write TAG VALUE` |
| RUN / STOP | `opmode [run\|stop]` |
| **Upload** PLC → file (full CPU backup) | `upload [-o file.s7pbkp]` |
| **Download** file → PLC (restore that backup) | `download file.s7pbkp [--run]` |
| Browser UI | `ui [--port 8080] [--read-only]` |

Siemens terms: *upload* goes from the PLC to the PC, *download* goes from the
PC to the PLC.

## What "upload / download" means here

These commands move a **full CPU backup image**: the program, hardware
configuration and data, as one file. That's what you need to save a known-good
CPU, clone it to a replacement CPU, or roll back after a bad change, without
TIA Portal.

Here's what this tool can't do, and why. On S7-1200/1500 the block-level
upload and download, plus online editing and compare, run over Siemens'
protected S7CommPlus protocol. Only TIA Portal implements that protocol, and
TIA Portal runs only on Windows. So to **change logic** you still need TIA
Portal. This tool keeps running machines backed up and lets you restore them.

## Quick start

```bash
# Live tags in the browser.  The password is prompted for if not given.
python3 s7online.py --host 10.200.2.134 --user admin ui
#  → open http://127.0.0.1:8080/

# Terminal
python3 s7online.py --host 10.200.2.134 --user admin info
python3 s7online.py --host 10.200.2.134 --user admin browse '"ST10000_Station_DB"'
python3 s7online.py --host 10.200.2.134 --user admin watch \
    '"ST10000_Station_DB".mainEquipmentModule.step' '"Line Speed"'
python3 s7online.py --host 10.200.2.134 --user admin write '"Line Speed"' 12.5

# Backup / restore
python3 s7online.py --host 10.200.2.134 --user admin upload -o cell1_2026-10-28.s7pbkp
python3 s7online.py --host 10.200.2.134 --user admin download cell1_2026-10-28.s7pbkp --run
```

Connection settings can also come from the environment: `S7_HOST`, `S7_USER`,
`S7_PASSWORD`, `S7_CAFILE`. Leave out `--user` to use the PLC's anonymous
("Everybody") rights.

**Tag paths** use the Web API's symbolic syntax. Put DB and PLC-tag names in
double quotes, then dotted members, then array indexes: `"DB name".struct.member`,
`"DB".arr[3]`, `"DB".matrix[1,2]`, and `"DB"."member with spaces"`. In a shell,
wrap the whole path in single quotes. You can only read elementary tags, so
expand structs and arrays down to their leaves. The UI tree does this for you.

**Write values** are converted to the tag's data type: `true/false/1/0` for
Bool, decimal or `0x..` for integer types, and floats for Real/LReal.

## Upload / download details

- The CPU **must be in STOP** for both. The CLI asks before stopping it, or
  stops it on `-y`. After an upload, it offers to return the CPU to RUN if it
  was running before. In the UI, press Stop first.
- **Download reboots the CPU twice.** The first transfer makes the CPU reboot
  into a restore mode, which formats its memory. The second transfer writes the
  image, and then the CPU reboots again and comes up in STOP. `--run` offers to
  start it afterwards. If the CPU is already in restore mode (for example after
  an interrupted restore), the tool skips straight to the second transfer.
- Download replaces everything on the CPU, including data block actual values.
  Make sure the machine is in a safe state.
- The backup file comes from the CPU and can only be restored to a compatible
  CPU. Check this on the target before you rely on it for spares.

## PLC setup (one time, in TIA Portal)

1. **Enable the web server.** CPU properties → *Web server* → activate the web
   server on this module, and allow access on the interface you connect
   through.
2. **Create a user and give them the web server rights you need.** Use *Users
   and roles* (TIA V17+) or *Web server → User management* (older versions).
   `info` prints the rights the logged-in user actually has:

   | Feature | Right shown by `info` |
   |---|---|
   | Read tags / watch | `read_value` |
   | Write tags | `write_value` |
   | RUN / STOP | `change_operating_mode` |
   | Upload (backup) | `backup_plc` |
   | Download (restore) | `restore_plc` |

3. **Make tags visible.** Tags in optimized and standard DBs both work, as long
   as the member is *Accessible from HMI/OPC UA/Web API*. That's on by default.
4. **Firmware.** Tag access needs a CPU firmware that has the Web API, which
   recent S7-1500 versions do. Backup and restore need newer firmware than tag
   access does: Siemens' reference client targets V3.0. On older firmware these
   commands fail with *method not found (check CPU firmware version)*.
5. Download the hardware configuration to the CPU.

### TLS certificate

The Web API is HTTPS-only. By default, the CPU presents a certificate generated
by TIA Portal, and Linux doesn't trust it. You have two options:

- `--cafile cpu.pem`: trust that certificate. Export it from TIA Portal's
  certificate manager, or save it from a browser. This is the recommended way.
- `--insecure`: skip verification. This is fine on an isolated machine network
  but not across the plant network.

## Browser UI

`ui` starts a local web page:

- **Program tree:** lazy-loaded from the CPU. Click a leaf to add it to the
  watch table. Arrays expand to their elements.
- **Watch table:** values refresh at the rate you set (500 ms by default). It
  has a write box per tag, and the list is remembered in the browser.
- **RUN / STOP** and **upload / download** have confirmation prompts, plus an
  activity log.

By default, it binds to `127.0.0.1`, so only someone on the same machine can
use it. To use it from another computer, either open an SSH tunnel
(`ssh -L 8080:127.0.0.1:8080 linuxbox`) or pass `--bind 0.0.0.0`. With
`--bind 0.0.0.0`, anyone who can reach the port can operate the PLC with the
logged-in user's rights. `--read-only` turns off writes, mode changes and
download for shared or monitoring screens.

## Trying it without a PLC

`s7sim.py` is a stand-in Web API with a small program, values that change in
RUN, and the same backup and restore flow, including both reboots:

```bash
python3 s7sim.py --port 8443 &
python3 s7online.py --http --host 127.0.0.1:8443 --user admin --password admin ui
```

## Relation to the equipment monitor

The collector (`collector/`) uses OPC UA for continuous logging into
TimescaleDB. `s7online` is a separate engineering tool for interactive work and
backups. It shares no code or configuration with the collector, and you can
run it next to the collector against the same CPU.

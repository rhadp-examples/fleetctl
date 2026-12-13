# 18_metrics_recordings: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 28](../adr/28-keep-the-metrics-recording-within-its-limits-in-the-qm-agent-and-convert-it-uninterpolated.md)
records the decisions.

**The conversion command.** The package has the image hold PCP's
OpenTelemetry exporter and `docs/device.md` name the command that converts
an archive, and expects that command to be the exporter,
`pcp2opentelemetry`. It cannot keep a sample's time: it replays an archive
on a grid from the archive's start with interpolated values, and nothing
turns that off. The documented command is `fleet-pcp2opentelemetry`, a
wrapper in QM that runs the exporter's own code with interpolation off;
every data point is then a sample of the recording, with its time and its
value.

**An archive that cannot be deleted.** The package says no archive is
deleted for the size while an older one is kept. When an archive cannot be
deleted whole, the size rule counts what is left of it and deletes the next
oldest in its place, so a newer archive can go while that older one stays,
though never the archive being written; the directory stays within its
limit as far as the archives that can be deleted allow.

**What a megabyte is.** 1 000 000 bytes, for every limit the package states
in MB.

**What else the image holds in QM.** Beyond the exporter and the label,
`python3-requests` (the exporter imports it), a tmpfiles.d entry that makes
the archive directory, and settings that keep PCP's housekeeping from
compressing, culling, merging or renaming the archives: without them the
files of before were not there, unchanged, after a reboot or an OS update.

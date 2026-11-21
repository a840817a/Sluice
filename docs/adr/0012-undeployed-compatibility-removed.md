# Compatibility with versions that were never deployed is removed

As of 2026-11-17 the gateway has never been deployed: no data directory, channel store or player outside development was written by an earlier version. Code that keeps old data and old names readable therefore protects nothing, and each such path is one more case every change has to keep working. We remove that compatibility instead of carrying it, and accept that a development data directory written by an older build may have to be cleared. Each section below withdraws one compatibility decision an earlier ADR or change made. Protection against formats changing in future, such as a state file's version check that discards a mismatching file, is not compatibility with the past and stays.

## Unencoded directories (ADR-0006)

ADR-0006 kept a period or representation directory written before the encoding existed readable: the rebuild took a name that does not decode as the raw ID it was written under, and read that directory in place. That is withdrawn. A directory whose name is not the canonical encoding of the ID it decodes to, including one that does not decode at all, is no longer read: the scan of a channel skips it and logs one warning naming its path, and a decrypt conversion skips it too. A representation's directory is always the one its ID encodes to, and an init is reused only from there.

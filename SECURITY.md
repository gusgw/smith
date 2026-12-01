# Security policy

## Reporting a fault

Please report a security fault privately, not in a public issue. On GitHub,
open the repository's **Security** tab and choose **Report a
vulnerability**; only the maintainer sees the report.

Say what the fault lets someone do, how to reproduce it, and which version
of smith you used (`smith --version`). If you have a fix in mind, describe
it in the report rather than in a public pull request.

smith has one maintainer, who will acknowledge a report as soon as they
can, agree with you when to make the fault public, and credit you unless you
would rather not be named.

## Supported versions

Only the latest release is supported. A fix comes in a new release.

## What smith protects

[docs/SECURITY-MODEL.md](docs/SECURITY-MODEL.md) says what smith protects
today and what it does not yet. A fault in something listed there as not
yet protected is already known, but a way to make it worse is still worth
reporting.

#!/bin/sh
# Records every RPM in an image, and refuses unsigned ones (TODO B14, decided 2026-12-02: record
# and diff, not lock). The Fedora bases follow their rolling tags (B17), and Fedora's update
# repositories keep only the newest build of each package, so versions aren't pinned; instead
# each image says exactly what it contains, and `hack/rpm-diff.sh` shows what changed between two
# builds.
#
# Usage, as the last package step of an image build:
#   rpm-manifest.sh /usr/share/velocor/rpms.txt rpm-keys.txt
#
# The manifest is sorted text: "# key <fingerprint> <name>" for each trusted signing key, then
# one line per package, tab-separated: name, epoch:version-release, arch, signing key ID.
# Trusted keys come from the repository (deploy/containers/rpm-keys.txt), not from the image: the
# bootc base has no key in its RPM database. A package with no signature, or one signed by any
# other key, fails the build: dnf checks signatures at install time, and this makes sure nothing
# got in around it, the base image's own packages included.
set -eu
out="${1:?usage: rpm-manifest.sh <output file> <trusted keys file>}"
keyfile="${2:?usage: rpm-manifest.sh <output file> <trusted keys file>}"
mkdir -p "$(dirname "$out")"

keys="$(sed -n 's/^\([0-9A-Fa-f]\{16,\}\)[[:space:]]\{1,\}\(.*\)$/\1\t\2/p' "$keyfile")"
[ -n "$keys" ] || { echo "rpm-manifest: no keys in $keyfile" >&2; exit 1; }

# The signature tags in order of preference; "(none)" when the package has none.
sigfmt='%|RSAHEADER?{%{RSAHEADER:pgpsig}}:{%|DSAHEADER?{%{DSAHEADER:pgpsig}}:{%|SIGPGP?{%{SIGPGP:pgpsig}}:{(none)}|}|}|'
rpm -qa --qf "%{NAME}\t%{EPOCHNUM}:%{VERSION}-%{RELEASE}\t%{ARCH}\t${sigfmt}\n" |
  awk -F'\t' -v keys="$keys" -v out="$out" '
    BEGIN {
      n = split(keys, k, "\n")
      for (i = 1; i <= n; i++) {
        split(k[i], f, "\t"); fp = tolower(f[1])
        trusted[fp] = 1
        header = header sprintf("# key %s %s\n", fp, f[2])
      }
    }
    $1 == "gpg-pubkey" { next }
    {
      id = ""
      if (match($4, /Key ID [0-9a-fA-F]+/)) id = tolower(substr($4, RSTART + 7, RLENGTH - 7))
      ok = 0
      if (id != "") for (fp in trusted) {
        # A signature names its key by the last 16 hex digits of the fingerprint.
        if (length(fp) >= length(id) && substr(fp, length(fp) - length(id) + 1) == id) ok = 1
      }
      if (!ok) { bad = bad sprintf("  %s-%s.%s: %s\n", $1, $2, $3, (id == "" ? "not signed" : "signed by unknown key " id)) }
      lines[NR] = sprintf("%s\t%s\t%s\t%s", $1, $2, $3, (id == "" ? "-" : id))
    }
    END {
      if (bad != "") { printf "rpm-manifest: packages without a trusted signature:\n%s", bad > "/dev/stderr"; exit 1 }
      printf "%s", header > out
      cmd = "sort >> \"" out "\""
      for (i in lines) print lines[i] | cmd
      close(cmd)
    }'
echo "rpm-manifest: $(grep -vc '^#' "$out") packages recorded in $out"

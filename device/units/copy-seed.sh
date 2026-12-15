#!/bin/sh
# Copies the seed a device was started with to /var/lib/fleet/seed.
#
# The seed is three files, endpoint, ca.crt and token, in a directory of the
# machine that runs the device. The device sees it as the shared directory
# with the tag `host`, where the machine can share one, and otherwise as a
# read-only drive with the label FLEETSEED. A device started without a seed
# has neither, which is no failure.
#
# The files are copied once: a device that has its three files keeps them,
# whatever it is started with later.
#
# The token admits one enrollment, so root alone reads it. That is enough for
# QM, which mounts the directory read-only: root in QM is root.

set -eu

seed=/var/lib/fleet/seed
mnt=/run/fleet-seed
drive=/dev/disk/by-label/FLEETSEED

# QM's container mounts the directory, seed or no seed. It has the type the
# fleet's SELinux policy module gives it, which QM is let read, and what
# is copied into it later takes the directory's type.
mkdir -p "$seed"
chmod 0755 "$seed"
restorecon -R "$seed"

if [ -e "$seed/endpoint" ] && [ -e "$seed/ca.crt" ] && [ -e "$seed/token" ]; then
    echo "copy-seed: $seed holds a seed already"
    exit 0
fi

mkdir -p "$mnt"
if mount -t virtiofs -o ro host "$mnt" 2>/dev/null; then
    from="the shared directory"
else
    # The drive has its name by label only once udev has read it, which can
    # be after this unit starts: a device without a shared directory waits up
    # to 10 s for it before it counts as one that was given no seed.
    tries=0
    while [ ! -e "$drive" ] && [ "$tries" -lt 20 ]; do
        sleep 0.5
        tries=$((tries + 1))
    done
    if [ -e "$drive" ] && mount -o ro "$drive" "$mnt"; then
        from="the drive FLEETSEED"
    else
        echo "copy-seed: the device was given no seed"
        exit 0
    fi
fi
trap 'umount "$mnt"' EXIT

for name in endpoint ca.crt token; do
    if [ ! -f "$mnt/$name" ]; then
        echo "copy-seed: $from holds no $name: nothing is copied" >&2
        exit 1
    fi
done
# Each file appears under its name only when it is whole, and the three are
# there together or the next boot copies again.
# No copy is readable by anyone but root before it has its mode.
for name in endpoint ca.crt token; do
    (umask 077 && cp "$mnt/$name" "$seed/.$name.new")
done
chmod 0644 "$seed/.endpoint.new" "$seed/.ca.crt.new"
chmod 0600 "$seed/.token.new"
for name in endpoint ca.crt token; do
    mv "$seed/.$name.new" "$seed/$name"
done
echo "copy-seed: copied the seed from $from"

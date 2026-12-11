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

set -eu

seed=/var/lib/fleet/seed
mnt=/run/fleet-seed

# QM's container mounts the directory, seed or no seed.
mkdir -p "$seed"

if [ -e "$seed/endpoint" ] && [ -e "$seed/ca.crt" ] && [ -e "$seed/token" ]; then
    echo "copy-seed: $seed holds a seed already"
    exit 0
fi

mkdir -p "$mnt"
if mount -t virtiofs -o ro host "$mnt" 2>/dev/null; then
    from="the shared directory"
elif [ -e /dev/disk/by-label/FLEETSEED ] && mount -o ro /dev/disk/by-label/FLEETSEED "$mnt"; then
    from="the drive FLEETSEED"
else
    echo "copy-seed: the device was given no seed"
    exit 0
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
for name in endpoint ca.crt token; do
    cp "$mnt/$name" "$seed/.$name.new"
done
for name in endpoint ca.crt token; do
    mv "$seed/.$name.new" "$seed/$name"
done
echo "copy-seed: copied the seed from $from"

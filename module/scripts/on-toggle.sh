#!/system/bin/sh
# inotifyd callback: $1 = event (n created, d deleted), $2 = dir, $3 = file
# Clean hosts before a pending uninstall reboots into an unmounted system.
case "$3" in disable|remove) ;; *) exit 0 ;; esac
case "$1" in
n) /data/adb/modules/android-tailscaled/system/bin/tailscaled.service stop ;;
d) [ -f "$2/disable" ] || [ -f "$2/remove" ] || /data/adb/modules/android-tailscaled/system/bin/tailscaled.service start ;;
esac

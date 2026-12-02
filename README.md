### If you have a Linux-based device on your home network, a Bluetooth adapter, and a Bluetooth speaker, this application is for you.
### Coded by  [qwen](http://chat.qwen.ai) (prompt and answer in the qwen-chat.txt), finished by me
It can be run as a system service. All settings are stored in a JSON file; to launch the program, you must provide the path to this configuration file.

Requires: mpv (playback engine, must be in PATH).
          pactl (pipewire-pulse or pulseaudio-utils) for audio outputs,
          bluez (bluetoothctl) for bluetooth device detection & pairing.
To run it as a system service you may need to run pulsaudio/pipewire from root and add root to pulse-access group
For ubuntu server 20.04 i did this:

stoping pulsaudio
```
systemctl --user stop pulseaudio.service
systemctl --user disable pulseaudio.service
systemctl --user stop pulseaudio.socket
systemctl --user disable pulseaudio.socket
sudo systemctl --global disable pulseaudio.service pulseaudio.socket
```
adding root to pulse-access
```
sudo adduser root pulse-access
```
edit /etc/pulse/client.conf -> autospawn = no

edit /etc/pulse/system.pa -> add bluetooth module load section from /etc/pulse/default.pa

In my case i copied this section from default.pa to system.pa
```
### Automatically load driver modules for Bluetooth hardware
.ifexists module-bluetooth-policy.so
load-module module-bluetooth-policy
.endif

.ifexists module-bluetooth-discover.so
load-module module-bluetooth-discover
.endif

```

create /etc/systemd/system/pulseaudio.service and add to it
```
[Unit]
Description=PulseAudio system server

[Service]
Type=notify
ExecStart=pulseaudio --daemonize=no --system --log-target=journal --exit-idle-time=-1

[Install]
WantedBy=multi-user.target
```
create /etc/systemd/system/qplay.service and add to it
```
[Unit]
Description=QPlay
Wants=network-online.target
After=network-online.target nss-lookup.target


[Service]
ExecStart=/bin/qplay /etc/qplay/config.json
StandardError=journal
Restart=on-failure
RestartSec=15

[Install]
WantedBy=default.target

```
start services and open address:port you specified in the config.json

how to find a link to audio stream on web page:

https://pblab.in/blog/find-radio-stream-url

https://72fm.com/guide/radio-stream-url-m3u

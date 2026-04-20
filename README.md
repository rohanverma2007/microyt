# microyt

very very low lines of code yt converter site to any quality/format

## backend

utilizes yt-dlp to download in the right quality and is served immediately to user

completely static page so the site will load perfectly on dillo/netsurf

written purely in golang (with HTML frontend)

## usage
```
hg clone https://hg.sr.ht/~verma/microyt
podman-compose build
podman-compose up -d
```

there is already pre-configured traefik settings for my usage to use as a example, so set it to work for your use

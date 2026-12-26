# Jemplex for HolyArrs

**J**ellyfin + **Em**by + **Plex**: one now playing page for all of them.

A Tautulli-style view of your media servers inside [HolyArrs](https://github.com/HolyArrs/HolyArrs). Use it with Plex, Jellyfin, Emby, or any mix of them at once.

- **Jemplex page** (Plugins → Jemplex, owner only): every stream with its artwork, poster, user, player, quality, Direct Play / Direct Stream / Transcode, progress and end time, plus a status chip for each server. Below that: 30-day stats, plays per day, the most watched shows, movies and music, platforms, servers, per-person watch time and a searchable history you can filter by server, person or type.
- **Stream controls** (on by default): **Stop** any stream, optionally with a message shown on the viewer's screen. On Jellyfin and Emby also **Pause**, **Resume** and **Message** without stopping (for Stop, the message pops up first, then the stream ends). Plex only lets a server stop a stream, showing your text as the reason, and needs Plex Pass for it. Turn the buttons off with the *Stream controls* setting.
- **Map tab** (optional, off by default): everyone streaming from outside your network, pinned on a world map by city, with lists of who is on your own network and whose place isn't known yet. Turn on *Viewer map* to use it; see [Viewer map](#viewer-map).
- **Looks:** follows your HolyArrs light or dark theme, with five accent colours.
- **Home card** (optional, off by default): a stream count or the full list. Everyone signed in to HolyArrs sees Home cards, so leave it off or on *Count only* if you'd rather not show who is watching what.

It talks to your own servers (their session lists and artwork, plus the stream controls you press). The only other site it may call is plex.tv, and only with *Viewer map* on. History is kept in the plugin's own data folder; a stream is saved when it ends, if it was watched for at least 30 seconds.

## Setup

Open **Plugins → Jemplex** after installing. Until everything you chose is connected, the page shows only its setup:

1. **Choose servers.** Pick Plex, Jellyfin, Emby, or any mix. Servers you leave off aren't checked and need no setup. The page saves this choice in the plugin's data folder (only which servers you use: never an address or a key). **Change servers** on the page reopens this step any time.
2. **Connect.** A checklist shows each chosen server and what's missing. Fill those in under the plugin's **Settings** (HolyArrs doesn't let plugin pages change settings, so keys are always typed there):
   - **Address**: how HolyArrs reaches the server, by name. In Docker that's usually the container name, like `http://plex:32400`, `http://jellyfin:8096` or `http://emby:8096`; a public address like `https://jellyfin.example.com` works too. Use a name, not a number like `192.168.1.5`: HolyArrs never lets plugins reach raw addresses.
   - **Plex token**: in Plex Web, any item → Get Info → View XML; it's after `X-Plex-Token=` in the address.
   - **Jellyfin API key**: Dashboard → API Keys → +.
   - **Emby API key**: Settings → Advanced → API Keys → New API Key.
3. **Allow.** Because HolyArrs keeps plugins off your network unless you allow a server, the page then lists your servers' addresses. In HolyArrs, go to **Plugins → Jemplex → Also allow your own server**, add each one and save. Keep every server you use in that list.

The checklist updates by itself every few seconds. Saving settings restarts the plugin; if the page stops updating, open Jemplex again.

## Settings

| Setting | What |
|---|---|
| Plex address / Plex token | e.g. `http://plex:32400` and your X-Plex-Token (secret) |
| Jellyfin address / Jellyfin API key | e.g. `http://jellyfin:8096` and an API key (secret) |
| Emby address / Emby API key | e.g. `http://emby:8096` and an API key (secret) |
| Check servers every (seconds) | 5–300, default 10 |
| Accent colour | Plex gold, Ocean, Violet, Rose, Emerald |
| Look | Dark, Light, Match system. Only used on older HolyArrs versions; newer ones set light or dark from the HolyArrs theme |
| Stream controls | On/off: Stop, Pause and Message buttons on each stream |
| Viewer map | On/off (default off): pin remote viewers on the Map tab. Needs Plex |
| Home card | Off / Count only / Full details |
| Keep history for (days) | default 365, at most 20000 plays |

## Permissions

`pages.add` (the Jemplex page) and `pages.home-widget` (the optional Home card). One website, `plex.tv`, used only for the viewer map. No folders.

## Viewer map

With *Viewer map* on, Jemplex asks Plex's location lookup (`https://plex.tv/api/v2/geoip`, the one Tautulli uses) roughly where each remote viewer's internet address is, and pins them on the Map tab.

- It uses your Plex token, so Plex has to be set up, even to place Jellyfin and Emby viewers.
- Addresses stay inside the plugin: they're kept in memory for a day so each one is looked up once, and they're never shown on the page, written to the data folder or sent anywhere but Plex. Streams from your own network aren't looked up.
- Places are approximate: Plex's guess for the address, usually the nearest city.
- **Jellyfin and Emby behind a reverse proxy or tunnel** (Cloudflare Tunnel, nginx, …): the server sees the proxy's address unless it trusts the proxy. In Jellyfin, add the proxy under Dashboard → Networking → *Known proxies*; Emby has a similar setting. Otherwise those viewers show as "on your network".
- The map is drawn from [Natural Earth](https://www.naturalearthdata.com/) 1:110m outlines (public domain), built into the plugin, so the page loads nothing from the internet.

## Notes

- HolyArrs' link to a plugin page lasts 10 minutes. After that the page stops refreshing and says so; open Jemplex again to carry on.
- The page refreshes by reloading itself, because HolyArrs' page sandbox lets plugin pages run inline script but not load other files.

## Run it from source (developer mode)

1. HolyArrs → Plugins → **Add** (+) → **Build with code** → **Turn on developer mode**.
2. Build for your server's CPU and copy `holyarrs-plugin.json` and the program, named `plugin`, into `<config>/plugins/_dev/jemplex/` (in Docker, `/config/plugins/_dev/jemplex/`).
3. On the Plugins page select **Install from folder**.

## Build and test

```sh
go vet ./... && go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -mod=readonly -o build/amd64/plugin .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -mod=readonly -o build/arm64/plugin .
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -mod=readonly -o build/armv7/plugin .
```

Licence: MIT.

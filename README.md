# Dewey

A small self-hosted audiobook server. One Go binary with a web player; it
remembers where each user is in each book.

## Run

    go build -o dewey .
    ./dewey -library ~/Audiobooks

Then open http://127.0.0.1:8080. The first account you create is the admin.
Create it before exposing the server to anyone else.

| Flag       | Default          |                                                        |
|------------|------------------|--------------------------------------------------------|
| `-library` | `./audiobooks`   | Folder containing your audiobooks (only ever read)     |
| `-data`    | `./data`         | Folder for the database (users, sessions and progress) |
| `-addr`    | `127.0.0.1:8080` | Use `:8080` to allow phones and other computers        |

Dewey speaks plain HTTP. Put it behind an HTTPS reverse proxy (one that sets
`X-Forwarded-Proto`) if it is reachable from outside your home network.

## Container image

GitHub Actions tests every push and builds images for amd64 and arm64 with
[ko](https://ko.build). Pushes to `main` publish `:latest`, version tags publish
`:v1.2.3`, and every image is also tagged with its commit.

    docker run -d --name dewey -p 127.0.0.1:8080:8080 \
      -v dewey:/home/nonroot -v ~/Audiobooks:/audiobooks:ro \
      ghcr.io/kjmancuso/dewey:latest -addr :8080 -library /audiobooks

`-addr` is needed because Dewey otherwise listens only inside the container. The
database is kept in the `dewey` volume. To build an image into your local Docker:

    KO_DOCKER_REPO=ko.local ko build . --bare --platform linux/arm64   # or amd64

## Kubernetes

| Path       | Answers 200 when                                                        | Use it for        |
|------------|-------------------------------------------------------------------------|-------------------|
| `/livez`   | the process is responding                                               | liveness          |
| `/healthz` | the data folder works, and the library has been scanned since startup   | readiness, uptime |

Neither needs a sign-in. A failing `/healthz` answers 503 and logs the reason.
Neither checks that the library is still reachable after the first scan, so a
NAS outage doesn't restart Dewey or take it offline.

```yaml
spec:
  replicas: 1            # only one Dewey may use a data folder
  strategy:
    type: Recreate       # stop the old one before starting the new one
  template:
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532   # lets Dewey write to the data volume
      containers:
        - name: dewey
          image: ghcr.io/kjmancuso/dewey:latest
          args: ["-addr=:8080", "-library=/audiobooks", "-data=/data"]
          ports:
            - name: http
              containerPort: 8080
          livenessProbe:
            httpGet: {path: /livez, port: http}
            periodSeconds: 30
            timeoutSeconds: 5
            failureThreshold: 3
          readinessProbe:
            httpGet: {path: /healthz, port: http}
            periodSeconds: 10
            timeoutSeconds: 3
            failureThreshold: 3
          volumeMounts:
            - {name: data, mountPath: /data}
            - {name: audiobooks, mountPath: /audiobooks, readOnly: true}
      volumes:
        - name: data
          persistentVolumeClaim: {claimName: dewey-data}
        - name: audiobooks
          persistentVolumeClaim: {claimName: audiobooks}
```

Keep the data volume on block storage: SQLite is unreliable over NFS and SMB.
The audiobooks volume can be either.

## Library layout

Supported files: mp3, m4a, m4b, aac, ogg, oga, opus, flac, wav. Playback depends on the
browser's support for the format.

    Audiobooks/
      Some Book.m4b            a file at the top level is a book
      Jane Austen/
        Emma/                  a folder of audio files is a book
          Chapter 1.mp3
          Chapter 2.mp3
          cover.jpg
      Dracula/
        CD 1/  CD 2/           numbered CD/Disc/Part folders are joined
      Stephen King/
        It.m4b  Misery.m4b     .m4b files are separate books, unless they
                               share an album tag

Titles, authors and covers come from the files' tags, falling back to file and
folder names and to an image in the folder. The library is scanned at startup
and when the admin chooses Rescan. Progress is tied to file paths, so moving or
renaming a book resets it.

Chapters inside `.m4b` and `.m4a` files are listed on the book's page and used by
the player's previous/next buttons and slider.

## Listening on several devices

Your position is saved to the server every few seconds, and when you pause, skip
or leave the page. Pressing play on another device continues from there and
pauses the first one, so an old tab can't overwrite newer progress.

## Users

The admin can create and delete users and change their passwords. Everyone can
change their own password. Deleting a user deletes their progress.

If the admin password is lost, stop Dewey and delete `dewey.db` in the data
folder to start over; this removes all users and progress.

## License

[MIT](LICENSE)

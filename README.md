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
| `-trusted-proxies` | none     | Proxies allowed to say who the client is, see below    |
| `-log-level` | `info`         | `debug`, `info`, `warn` or `error`                     |
| `-replace-stale-pod` | off  | Recover from NFS restarts, see [Kubernetes](#kubernetes) |
| `-ldap-…`  | none             | Shared accounts, see [LDAP](#ldap)                     |

Dewey speaks plain HTTP. Put it behind an HTTPS reverse proxy (one that sets
`X-Forwarded-Proto`) if it is reachable from outside your home network.

Behind a proxy, every request seems to come from the proxy. To get the real
addresses in the sign-in history and the log, list the proxy's address or range,
such as `-trusted-proxies=10.0.0.0/8`. Dewey then uses the last address in the
`X-Forwarded-For` header from those machines. Anyone in the range can pretend to
have another address, so don't include the network your users are on.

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
          args: ["-addr=:8080", "-library=/audiobooks", "-data=/data",
                 "-trusted-proxies=10.0.0.0/8"]  # the range of your ingress pods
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

### When the NFS server restarts

Dewey checks the library every 15 seconds and rescans it after an outage. But a
restart of the NFS server can leave the mount permanently broken ("stale file
handle"). Restarting the container doesn't help, because volumes stay mounted as
long as the pod exists: the pod has to be replaced.

With `-replace-stale-pod`, Dewey deletes its own pod once the library has been
stale for a minute, and the Deployment starts a new one with a fresh mount. It
needs permission to do so. Kubernetes can't limit that to a single pod of a
Deployment, so give Dewey a namespace of its own:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata: {name: dewey, namespace: dewey}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: dewey-replace-pod, namespace: dewey}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: dewey-replace-pod, namespace: dewey}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: dewey-replace-pod}
subjects:
  - {kind: ServiceAccount, name: dewey, namespace: dewey}
```

Then set `serviceAccountName: dewey` in the pod's `spec` and add
`-replace-stale-pod` to `args`. Without the flag, Dewey only logs the problem.

## Logs

Dewey logs to standard error, so `kubectl logs` shows it: one line per request,
plus a line for each sign-in, account change, library scan, download and press of
play. Lines include usernames, book titles and network addresses, but never
passwords or session tokens. `ip` is the proxy's address unless it is one of the
`-trusted-proxies`; `forwarded_for` is what the request claimed.

Health checks, audio, covers and position saves come every few seconds, so they
only appear at the `debug` level (`-log-level=debug`) unless they fail.

## Library layout

Supported files: mp3, m4a, m4b, aac, ogg, oga, opus, flac, wav. Playback depends on the
browser's support for the format.

    Audiobooks/
      The Expanse/                       a series
        1 - Leviathan Wakes.m4b          a book in one file
        1.5 - The Butcher.m4b
        2 - Caliban's War/               a book in several files
          1 - Prologue.mp3
          2 - Bobbie.mp3
      Some Book.m4b                      a file at the top level is a book
      Jane Austen/
        Emma/                            a folder of audio files is a book
          Chapter 1.mp3
          Chapter 2.mp3
          cover.jpg
      Dracula/
        CD 1/  CD 2/                     numbered CD/Disc/Part folders are joined
      Stephen King/
        It.m4b  Misery.m4b               other .m4b files are separate books,
                                         unless they share an album tag

A series is a folder, at any depth, holding books named `number - name`.
`Book 1 - Name`, `01 - Name` and `01. Name` work too. Numbers and titles come
from these names, and chapter files named `number - name` are shown without the
number.

Numbered `.m4b` files are always separate books. Files of other types that sit
directly in a folder, like `Dune/1 - Dune.mp3`, could also be the chapters of
one book. They count as books of a series if each has its own album tag, or if
the folder also has a numbered `.m4b` or numbered book folder. To be certain,
put each book in a folder: `Dune/1 - Dune/1 - Dune.mp3`.

Other titles, and authors and covers, come from the files' tags, falling back to
file and folder names and to an image in the folder. An image named like the
book (`1 - Leviathan Wakes.jpg`) also works. The library is scanned at startup
and when the admin chooses Rescan. Progress is tied to file paths, so moving or
renaming a book resets it.

Shows with seasons and episodes work too:

    Audiobooks/
      Some Show/                         a series
        Season 01/                       a book
          S01E01 - Pilot/                an episode
            S01E01 - Pilot - 01 - Scene 1.mp3
            S01E01 - Pilot - 02 - Scene 2.mp3
        Bonus/                           other folders come after the seasons
          B0 - Outtakes.mp3

Episodes are listed by name on the book's page. The folder for each one is
optional: files named like `S01E02-03 - Scene 2.mp3` are grouped as well. An
episode shows the image embedded in its first file, or else one in its folder,
or in its other files, or else the book's cover. Seasons and extras without any
art use an image in the show's folder, or else the cover of another season.

Chapters inside `.m4b` and `.m4a` files are listed on the book's page and used by
the player's previous/next buttons and slider.

## Downloads

Every user can download a book from its page. A book in one file downloads as
the original file, and one in several files as a ZIP.

## Listening on several devices

Your position is saved to the server every few seconds, and when you pause, skip
or leave the page. Pressing play on another device continues from there and
pauses the first one, so an old tab can't overwrite newer progress.

## Users

The admin can create and delete users and change their passwords. Everyone can
change their own password. Deleting a user deletes their progress and sign-in
history.

**Sign-in history** on the Users page shows the admin when each user signed in,
and from which IP address, for their last 500 sign-ins. A sign-in lasts 90 days,
so this is not a list of visits. Failed attempts are only in the log.

If the admin password is lost, stop Dewey and delete `dewey.db` in the data
folder to start over; this removes all users and progress.

## LDAP

Dewey can check passwords against an LDAP server, so that people use the same
account as in your other apps. It is written for [LLDAP](https://github.com/lldap/lldap);
other servers work if users have `uid` and `memberOf` attributes.

    DEWEY_LDAP_PASSWORD=... ./dewey \
      -ldap-url ldap://lldap:3890 \
      -ldap-base ou=people,dc=example,dc=com \
      -ldap-bind-dn uid=dewey,ou=people,dc=example,dc=com \
      -ldap-admin-group dewey_admins \
      -ldap-user-group dewey_users

`-ldap-bind-dn` is an account that Dewey uses to look people up. In LLDAP, put it
in the `lldap_strict_readonly` group; without it, nobody can sign in with LDAP
and Dewey logs that the account can't see other users. Passwords cross the
network unencrypted with `ldap://`, so use `ldaps://` unless both ends are on a
network you trust.

- **Who can sign in:** members of `-ldap-user-group`, and admins. Without that
  setting, it is everyone in the directory. Dewey creates their account the first
  time. Dewey's own accounts don't need the group.
- **Existing accounts are matched by username** and keep their progress. The old
  password works until the first sign-in with the LDAP one, and never after that.
- **Admins** are the members of `-ldap-admin-group`.
- **The admin created during setup is separate.** Its Dewey password always
  works, even when LDAP is down, and it is always an admin. If the directory has
  a user with the same name who may sign in, their LDAP password works for it
  too.
- **Changes in the directory** reach Dewey within 15 minutes: people who were
  removed from it, or from the user group, are signed out, and admin rights
  follow the group. Changing a password in LDAP doesn't sign out devices that
  are already signed in.

Removing someone from the directory keeps their progress in case they return.
Delete them in Dewey as well before giving their username to someone else.

If you stop using LDAP, the admin can set new passwords for its users in Dewey.

## License

[MIT](LICENSE)

# buckethost

Single container for agent-authored static buckets. Three API routes; the bucket word is both the name and the write capability.

## Build and run

```sh
docker build -t buckethost .
docker run -d --name buckethost -p 8000:8000 -v buckethost-data:/data \
  -e ADMIN_TOKEN=change-me buckethost
```

## API

| Method | Path | Headers | Behavior |
|---|---|---|---|
| `POST` | `/write` | `X-Bucket` optional | Upload files. Without the header a bucket is created and its word returned (`201`). With an existing word the upload is merged in (`200`); unknown words get `404`. |
| `GET` | `/ls` | `X-Bucket` | JSON file listing. |
| `GET` | `/get` | `X-Bucket`, `X-Path` optional | File bytes. No `X-Path` serves `index.html`, or a generated listing when that file is absent. |
| `GET` | `/<bucket>` | none | Redirects to `/<bucket>/`. |
| `GET` | `/<bucket>/<path>` | none | Public static view of the bucket; `/` serves `index.html` or a linked generated listing. |

Accepted bodies: multipart (`filename` carries the relative path), zip, tar, tar.gz, or a brotli-compressed body via `Content-Encoding: br`.

```sh
# create from a directory
(cd site && zip -r ../site.zip .)
curl -s -X POST --data-binary @site.zip -H 'Content-Type: application/zip' \
  localhost:8000/write
# => {"bucket":"mongoose","files":2}

# update an existing bucket
curl -s -X POST --data-binary @site.zip -H 'Content-Type: application/zip' \
  -H 'X-Bucket: mongoose' localhost:8000/write

# list and read
curl -s -H 'X-Bucket: mongoose' localhost:8000/ls
curl -s -H 'X-Bucket: mongoose' -H 'X-Path: css/site.css' localhost:8000/get
```

## Management page

`GET /` lists buckets with file counts, sizes and age; each name links to `http://host/<bucket>/`. Select buckets and delete them, or delete every bucket not modified in the last N days. Set `ADMIN_TOKEN` to require HTTP Basic auth (any username, token as password); unset means the page is open.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `DATA_DIR` | `/data` | bucket storage root |
| `PORT` | `8000` | listen port |
| `MAX_UPLOAD_MB` | `32` | request body cap |
| `MAX_BUCKET_MB` | `128` | extracted bytes per bucket |
| `MAX_FILES` | `2000` | entries per upload |
| `ADMIN_TOKEN` | unset | Basic auth password for the management page |

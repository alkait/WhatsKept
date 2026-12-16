whatskept has no such file. If the path is wrong, correct it. If the file is on another machine, voice_file needs an https URL that returns the raw audio on a plain GET (not a share page or a private-network address). Unless the user has already chosen, offer these two options and wait for the answer:

1. Their own storage (best if the audio is sensitive), e.g. a presigned S3/R2 link.
2. tmp0.cc, a public file host: the link works for 10 minutes, and the file is deleted right after sending, or within 1 hour if that fails. The host could technically access the audio.

For option 2:
- POST multipart `file` and `expires=1h` to https://tmp0.cc/api/v1/upload; keep `fileId` and `deleteToken`.
- POST JSON {"fileId": "…", "ttl": 600} to https://tmp0.cc/api/v1/signed/generate and pass the `signedUrl` it returns as voice_file, not `fullUrl` or `directDownloadUrl`.
- Once sent, DELETE https://tmp0.cc/api/file/{fileId}?token={deleteToken}

If tmp0.cc fails, tell the user and offer option 1; don't try other hosts on your own.

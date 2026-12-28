whatskept has no such file. If the path is wrong, correct it. If the file is on the machine you run commands on, not whatskept's, upload it — this address takes one file, within 10 minutes, and needs no other credentials:

curl -sS -T {{path}} '{{url}}'

It answers whether the file was accepted. If refused, fix the file and run it again. Then, within 10 minutes, call send again with {{arg}}: "{{ref}}" in place of the path.

If your environment blocks the address, tell the user to allow {{host}} in it. Don't put the file on a public file host unless the user asks for that.

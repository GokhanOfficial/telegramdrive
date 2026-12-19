Generated on ARM64 with the official 7-Zip 23.01 console. The public test
password is `fixture`. Split tests divide the bytes in memory.

```sh
echo 'archive fixture' > sample.txt
7zz a -pfixture -mem=ZipCrypto legacy.zip sample.txt
7zz a -pfixture -mem=AES256 aes.zip sample.txt
7zz a -pfixture -mhe=on locked.7z sample.txt
7zz a plain.7z sample.txt
```

RARLAB RAR 6.24 for Linux generated the RAR samples with the same sample.txt.

```sh
rar a -ma4 old.rar sample.txt
rar a -ma5 new.rar sample.txt
rar a -ma5 -hpfixture hidden.rar sample.txt
python3 -c 'open("multi.txt","wb").write(b"sample"*2500)'
rar a -ma5 -m0 -v6k split.rar multi.txt
rar a -ma4 -vn -m0 -v6k oldsplit.rar multi.txt
```

Python's standard library generated a tiny ZIP64 archive by lowering its
writing threshold in a separate process.

```python
import zipfile
with zipfile.ZipFile("zip64.zip", "w") as archive:
    zipfile.ZIP64_LIMIT = 1
    archive.writestr("sample.txt", b"archive fixture\n")
```

import zipfile,os
root=r'D:\工作流目录\autoegress\mod'
out=r'D:\工作流目录\Auto-Egress-v1.0.0.zip'
# 说明文件加 BOM
p=os.path.join(root,'使用说明.txt')
b=open(p,'rb').read()
if not b.startswith(b'\xef\xbb\xbf'):
    open(p,'wb').write(b'\xef\xbb\xbf'+b)
if os.path.exists(out): os.remove(out)
with zipfile.ZipFile(out,'w',zipfile.ZIP_DEFLATED,compresslevel=6) as z:
    for base,dirs,files in os.walk(root):
        for f in files:
            fp=os.path.join(base,f); arc=os.path.relpath(fp,root).replace('\\','/')
            zi=zipfile.ZipInfo(arc)
            perm=0o755 if (f.endswith('.sh') or f=='mihomo') else 0o644
            zi.external_attr=perm<<16
            zi.compress_type=zipfile.ZIP_DEFLATED
            with open(fp,'rb') as h: z.writestr(zi,h.read())
print('OUT',out,os.path.getsize(out))

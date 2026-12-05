import zipfile,os,re
root=r'D:\工作流目录\autoegress\mod'
# 版本号从 module.prop 读，避免包名与模块信息脱节
ver='v1.0.0'
for line in open(os.path.join(root,'module.prop'),encoding='utf-8'):
    if line.startswith('version='):
        ver=line.split('=',1)[1].strip()
out=os.path.join(r'D:\工作流目录','DirectFirst-%s.zip'%ver)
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

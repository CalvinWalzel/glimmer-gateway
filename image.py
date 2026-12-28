"""Create a deterministic Linux/amd64 container archive without a local daemon."""
from hashlib import sha256
from pathlib import Path
import io, json, tarfile, struct, zipfile

dist=Path(__file__).resolve().parents[1]/'dist'
binary=(dist/'glimmer-gateway-linux-amd64').read_bytes()
assert binary[:6]==b'\x7fELF\x02\x01' and int.from_bytes(binary[18:20],'little')==62
phoff=struct.unpack_from('<Q',binary,32)[0]
size,count=struct.unpack_from('<HH',binary,54)
assert all(struct.unpack_from('<I',binary,phoff+i*size)[0]!=3 for i in range(count)), 'runtime loader required'

def add(tar,path,data,mode=0o644):
    item=tarfile.TarInfo(path)
    item.mode=mode
    item.size=len(data)
    tar.addfile(item,io.BytesIO(data))

def encode(o):
    return json.dumps(o,sort_keys=True,separators=(',',':')).encode()

def name(desc):
    return 'blobs/'+desc['digest'].replace(':','/')

layer=io.BytesIO()
with tarfile.open(fileobj=layer,mode='w') as t:
    add(t,'gateway',binary,0o755)
out=dist/'glimmer-gateway-amd64.tar'
tag='glimmer-gateway:trial'
with tarfile.open(out,'w') as t:
    def blob(data,kind):
        desc={'mediaType':'application/vnd.oci.image.'+kind,'digest':'sha256:'+sha256(data).hexdigest(),'size':len(data)}
        add(t,name(desc),data)
        return desc
    fs=blob(layer.getvalue(),'layer.v1.tar')
    config=blob(encode({'architecture':'amd64','os':'linux','config':{'User':'65532:65532','Entrypoint':['/gateway']},
        'rootfs':{'type':'layers','diff_ids':[fs['digest']]}}),'config.v1+json')
    manifest=blob(encode({'schemaVersion':2,'mediaType':'application/vnd.oci.image.manifest.v1+json',
        'config':config,'layers':[fs]}),'manifest.v1+json')
    manifest['platform']={'os':'linux','architecture':'amd64'}
    manifest['annotations']={'org.opencontainers.image.ref.name':tag,'io.containerd.image.name':'docker.io/library/'+tag}
    add(t,'oci-layout',encode({'imageLayoutVersion':'1.0.0'}))
    add(t,'index.json',encode({'schemaVersion':2,'mediaType':'application/vnd.oci.image.index.v1+json','manifests':[manifest]}))
    add(t,'manifest.json',encode([{'Config':name(config),'RepoTags':[tag],'Layers':[name(fs)]}]))

with tarfile.open(out) as t:
    def get(desc):
        data=t.extractfile(name(desc)).read()
        assert len(data)==desc['size'] and 'sha256:'+sha256(data).hexdigest()==desc['digest']
        return data
    m=json.loads(get(json.load(t.extractfile('index.json'))['manifests'][0]))
    cfg=json.loads(get(m['config']))
    assert cfg['config']=={'User':'65532:65532','Entrypoint':['/gateway']}
    assert json.load(t.extractfile('manifest.json'))==[{'Config':name(m['config']),'RepoTags':[tag],'Layers':[name(m['layers'][0])]}]
    assert cfg['rootfs']['diff_ids']==[m['layers'][0]['digest']]
    with tarfile.open(fileobj=io.BytesIO(get(m['layers'][0]))) as root:
        assert root.getnames()==['gateway'] and root.extractfile('gateway').read()==binary
        assert root.getmember('gateway').mode==0o755
print('Verified Linux x86-64 ELF, static entrypoint, archive digests and layer contents:',out.name)

# Explicit allowlist. Do not copy deployment secrets or the working directory.
src=Path(__file__).resolve().parent
files=[out,src/'compose.yaml',src/'.env.example',src/'README.md']
bundle=dist/'glimmer-gateway-amd64.zip'
with zipfile.ZipFile(bundle,'w',zipfile.ZIP_DEFLATED) as z:
    for f in files:
        z.write(f,f.name)
with zipfile.ZipFile(bundle) as z:
    assert z.namelist()==[f.name for f in files] and z.testzip() is None
    assert all(z.read(f.name)==f.read_bytes() for f in files)
print('Verified offline bundle:',bundle.name)

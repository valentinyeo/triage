package main

const voiceWorker = `import base64,datetime,glob,hashlib,importlib.metadata,importlib.util,json,os,pathlib,shutil,socket,subprocess,sys,time,urllib.request

def fail():
    raise ValueError('voice processing failed')

def deny(*args,**kwargs):
    raise PermissionError('network unavailable')

def read_data(path,maximum):
    if not path.is_file() or path.stat().st_size>maximum: fail()
    return path.read_bytes()

def resolve(req):
    base=pathlib.Path(os.environ['LOCALAPPDATA'])/'Messages'
    chat=req['account']+':'+req['chat']
    if not req['account'] or ':' in req['account'] or not req['chat'] or ':' in req['chat']: fail()
    matches=[]
    for chats in base.glob('hub-chats-*.json'):
        tag=chats.name[len('hub-chats-'):-len('.json')]
        if not tag or any(c not in '0123456789abcdef' for c in tag): continue
        doc=json.loads(read_data(chats,8*1024*1024))
        found=[x for x in doc.get('data',[]) if x.get('provider')=='whatsapp' and x.get('jid')==chat]
        if len(found)!=1: continue
        files=base/('hub-msg-cache-'+tag)
        for path in files.glob('*.msg'):
            with path.open('rb') as f:
                header=f.readline(64).decode('utf-8').rstrip('\n')
                account=f.readline(256).decode('utf-8').rstrip('\n')
                jid=f.readline(512).decode('utf-8').rstrip('\n')
                if header!='wazig-msg-cache v2' or account!=tag or jid!=chat: continue
                payload=f.read(16*1024*1024+1)
                if len(payload)>16*1024*1024: fail()
            doc=json.loads(payload)
            rows=doc.get('data',{}).get('messages',[])
            if not isinstance(rows,list): fail()
            matches.append((tag,rows))
    if len(matches)!=1: fail()
    tag,rows=matches[0]
    media_root=(base/'hub-media').resolve()
    out=[]
    for requested in req['messages']:
        found=[row for row in rows if row.get('MsgID')==requested['id'] and row.get('ChatJID')==chat and row.get('MediaType')=='audio']
        if len(found)!=1: fail()
        row=found[0]
        if bool(row.get('FromMe'))!=requested['from_me']: fail()
        if datetime.datetime.fromisoformat(row.get('Timestamp','').replace('Z','+00:00')) != datetime.datetime.fromisoformat(requested['timestamp'].replace('Z','+00:00')): fail()
        audio=pathlib.Path(row.get('LocalPath','')).resolve()
        if audio.parent!=media_root or not audio.is_file(): fail()
        data=read_data(audio,64*1024*1024)
        if not data: fail()
        digest=hashlib.sha256(data).hexdigest()
        if requested.get('audio_sha256') and requested['audio_sha256']!=digest: fail()
        sidecar=pathlib.Path(str(audio)+'.raw.txt')
        raw=None
        if sidecar.is_file():
            raw=read_data(sidecar,64*1024).decode('utf-8').strip()
            if not raw or raw.startswith(('1.','1)')) or raw[:4].lower()=='gist': raw=None
        out.append({'id':requested['id'],'source_account':tag,'audio_sha256':digest,'raw':raw,'_audio':data})
    return out

def main():
    deadline=time.monotonic()+70
    request=json.loads(base64.b64decode(sys.argv[1],validate=True))
    if len(request.get('messages',[]))>5 or len(request.get('messages',[]))==0: fail()
    items=resolve(request)
    if request.get('transcribe'):
        import ctypes
        key=hashlib.sha256(json.dumps([request['account'],request['chat'],[m['id'] for m in request['messages']]],sort_keys=True).encode()).hexdigest()
        kernel=ctypes.WinDLL('kernel32',use_last_error=True)
        kernel.CreateMutexW.argtypes=[ctypes.c_void_p,ctypes.c_int,ctypes.c_wchar_p]
        kernel.CreateMutexW.restype=ctypes.c_void_p
        ctypes.set_last_error(0)
        mutex=kernel.CreateMutexW(None,True,'Local\\triage-voice-'+key)
        if not mutex or ctypes.get_last_error()==183: fail()
        original=socket.socket
        class BlockSocket(original):
            def __new__(cls,*args,**kwargs): return deny()
        socket.socket=BlockSocket
        socket.create_connection=deny
        socket.getaddrinfo=deny
        urllib.request.urlopen=deny
        if sys.version_info[:2] != (3,14) or not pathlib.Path(sys.executable).is_file() or not pathlib.Path(sys.executable).drive: fail()
        packages=pathlib.Path(os.environ['LOCALAPPDATA'])/'Programs'/'Python'/('Python%d%d'%sys.version_info[:2])/'Lib'/'site-packages'
        sys.path.append(str(packages))
        spec=importlib.util.find_spec('whisper')
        if spec is None or pathlib.Path(spec.origin).resolve()!=(packages/'whisper'/'__init__.py').resolve(): fail()
        if importlib.metadata.version('openai-whisper')!='20250625': fail()
        torch_spec=importlib.util.find_spec('torch')
        if torch_spec is None or pathlib.Path(torch_spec.origin).resolve()!=(packages/'torch'/'__init__.py').resolve() or importlib.metadata.version('torch')!='2.11.0': fail()
        import torch
        if torch.__version__!='2.11.0+cpu': fail()
        torch.set_num_threads(2)
        torch.set_num_interop_threads(1)
        import whisper
        whisper._download=deny
        import numpy as np
        model=pathlib.Path(os.environ['USERPROFILE'])/'.cache'/'whisper'/'base.pt'
        if hashlib.sha256(read_data(model,200*1024*1024)).hexdigest()!='ed3a0b6b1c0edf879ad9b11b1af5a0e6ab5db9205f891f668f8b0e6c6326e34e': fail()
        ffmpeg_name=shutil.which('ffmpeg.exe')
        if not ffmpeg_name: fail()
        ffmpeg=pathlib.Path(ffmpeg_name).resolve()
        if not ffmpeg.is_file() or not ffmpeg.drive or ffmpeg.drive.startswith('\\'): fail()
        decoded=[]
        total_decoded=0
        for item in items:
            if item['raw'] is not None: decoded.append(None); continue
            remaining=deadline-time.monotonic()
            if remaining<1: fail()
            p=subprocess.run([str(ffmpeg),'-nostdin','-v','error','-protocol_whitelist','pipe','-i','pipe:0','-f','s16le','-ac','1','-acodec','pcm_s16le','-ar','16000','-fs','33554432','pipe:1'],input=item['_audio'],stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=min(60,remaining),check=True)
            total_decoded+=len(p.stdout)
            if not p.stdout or len(p.stdout)>=32*1024*1024 or total_decoded>128*1024*1024: fail()
            decoded.append(np.frombuffer(p.stdout,dtype=np.int16).astype(np.float32)/32768.0)
        net=whisper.load_model(str(model),device='cpu')
        for item,data in zip(items,decoded):
            if data is None: continue
            result=whisper.transcribe(net,data,verbose=None,task='transcribe',fp16=False,initial_prompt=None)
            text=result['text'].strip()
            if not text: fail()
            item['raw']=text
    for item in items: del item['_audio']
    print(json.dumps({'ok':True,'items':items},ensure_ascii=True))

try:
    main()
except BaseException:
    print(json.dumps({'ok':False,'error':'voice processing failed'}))
    sys.exit(1)
`

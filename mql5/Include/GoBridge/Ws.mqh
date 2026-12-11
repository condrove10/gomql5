//+------------------------------------------------------------------+
//| Ws.mqh - RFC 6455 WebSocket client on MQL5 sockets               |
//|                                                                  |
//| Client side only, no TLS, no extensions (permessage-deflate is   |
//| never offered). Non-blocking after the TCP connect: the opening  |
//| handshake and all frames are handled in Pump(), which the EA     |
//| calls from OnTimer. Data frames (text, binary, continuation) are |
//| appended to the caller's byte buffer as one stream, which is     |
//| what a stream protocol such as NATS needs. Pings are answered,   |
//| close frames are echoed.                                         |
//| MIT License - https://github.com/condrove10/gomql5               |
//+------------------------------------------------------------------+
#ifndef GOBRIDGE_WS_MQH
#define GOBRIDGE_WS_MQH

#define WS_GUID          "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
#define WS_MAX_FRAME     67108864 // 64 MiB: a 32 MiB NATS message plus its protocol line
#define WS_MAX_HEAD      16384    // largest HTTP response head accepted in the handshake
#define WS_HANDSHAKE_MS  5000

#define WS_OP_CONT   0x0
#define WS_OP_TEXT   0x1
#define WS_OP_BINARY 0x2
#define WS_OP_CLOSE  0x8
#define WS_OP_PING   0x9
#define WS_OP_PONG   0xA

#define WS_CLOSED    0
#define WS_HANDSHAKE 1
#define WS_OPEN      2

//+------------------------------------------------------------------+
//| Socket and byte helpers (shared with Nats.mqh)                   |
//+------------------------------------------------------------------+
// UTF-8 bytes of s without the terminating zero; returns the byte count.
int StrToBytes(const string s,uchar &out[])
  {
   ArrayResize(out,0);
   if(s=="")
      return 0;
   int n=StringToCharArray(s,out,0,WHOLE_ARRAY,CP_UTF8);
   if(n>0 && out[n-1]==0)
      n--;
   ArrayResize(out,n);
   return n;
  }

// Appends n bytes of src (from src_start) to dst.
void BytesAppend(uchar &dst[],const uchar &src[],const int src_start,const int n)
  {
   if(n<=0)
      return;
   int old=ArraySize(dst);
   ArrayResize(dst,old+n,65536);
   ArrayCopy(dst,src,old,src_start,n);
  }

// Opens a TCP connection; on failure returns INVALID_HANDLE and a message in err.
int SockOpen(const string host,const uint port,const uint timeout_ms,string &err)
  {
   ResetLastError();
   int s=SocketCreate();
   if(s==INVALID_HANDLE)
     {
      err=StringFormat("SocketCreate failed: %d",GetLastError());
      return INVALID_HANDLE;
     }
   if(!SocketConnect(s,host,port,timeout_ms))
     {
      int e=GetLastError();
      if(e==4014)
         err=StringFormat("connect %s:%u not allowed (4014): add '%s' to Tools > Options > Expert Advisors > Allow WebRequest for listed URL",host,port,host);
      else
         err=StringFormat("connect %s:%u failed: %d",host,port,e);
      SocketClose(s);
      return INVALID_HANDLE;
     }
   SocketTimeouts(s,5000,5000);
   return s;
  }

// Sends all n bytes of buf (blocking, like the direct transport's SendFrame).
bool SockSendAll(const int sock,uchar &buf[],const int n,string &err)
  {
   int left=n;
   if(left<ArraySize(buf))
      ArrayResize(buf,left);
   while(left>0)
     {
      int sent=SocketSend(sock,buf,(uint)left);
      if(sent<=0)
        {
         err=StringFormat("send failed: %d",GetLastError());
         return false;
        }
      left-=sent;
      if(left>0)
         ArrayRemove(buf,0,sent);
     }
   return true;
  }

// Appends everything readable now to acc. Returns the bytes read, or -1 when
// the socket failed or the peer closed it.
int SockReadAvail(const int sock,uchar &acc[],string &err)
  {
   int total=0;
   uint avail=SocketIsReadable(sock);
   while(avail>0)
     {
      uchar tmp[];
      int got=SocketRead(sock,tmp,avail,100);
      if(got<=0)
        {
         // A peer that closes right after its last bytes (nats-server's
         // -ERR 'Authorization Violation', an HTTP 400 refusing the
         // upgrade, a close frame) makes the terminal report it readable
         // again and then fail the read (5273). Hand over what was read
         // first, so the caller sees the reason; the next call reports
         // the failure.
         if(total>0)
            return total;
         err=StringFormat("read failed: %d",GetLastError());
         return -1;
        }
      BytesAppend(acc,tmp,0,got);
      total+=got;
      avail=SocketIsReadable(sock);
     }
   if(total==0 && !SocketIsConnected(sock))
     {
      err="peer closed";
      return -1;
     }
   return total;
  }

// Index of "\r\n\r\n" in b[from..n), or -1.
int FindHeadEnd(const uchar &b[],const int from,const int n)
  {
   for(int i=from; i+3<n; i++)
      if(b[i]=='\r' && b[i+1]=='\n' && b[i+2]=='\r' && b[i+3]=='\n')
         return i;
   return -1;
  }

//+------------------------------------------------------------------+
//| WebSocket client                                                 |
//+------------------------------------------------------------------+
class CWsClient
  {
private:
   int               m_sock;
   int               m_state;
   bool              m_hs_failed;   // failed before the connection was open
   bool              m_close_sent;
   bool              m_in_message;  // inside a fragmented data message
   string            m_err;
   string            m_accept;      // expected Sec-WebSocket-Accept
   ulong             m_deadline;
   uchar             m_rx[];

   bool              Fail(const string why)
     {
      m_err=why;
      if(m_state!=WS_OPEN)
         m_hs_failed=true;
      Drop();
      return false;
     }

   void              Drop(void)
     {
      if(m_sock!=INVALID_HANDLE)
         SocketClose(m_sock);
      m_sock=INVALID_HANDLE;
      m_state=WS_CLOSED;
      ArrayResize(m_rx,0);
     }

   static string     Base64(const uchar &data[])
     {
      uchar key[], out[];
      ArrayResize(key,0);
      if(CryptEncode(CRYPT_BASE64,data,key,out)<=0)
         return "";
      return CharArrayToString(out,0,ArraySize(out),CP_UTF8);
     }

   // base64(SHA1(key + GUID)), RFC 6455 section 4.2.2.
   static string     AcceptFor(const string key)
     {
      uchar src[], none[], hash[];
      StrToBytes(key+WS_GUID,src);
      ArrayResize(none,0);
      if(CryptEncode(CRYPT_HASH_SHA1,src,none,hash)!=20)
         return "";
      return Base64(hash);
     }

   bool              ParseHandshake(const int head_end)
     {
      string head=CharArrayToString(m_rx,0,head_end,CP_UTF8);
      string lines[];
      int n=StringSplit(head,'\n',lines);
      if(n<1)
         return Fail("ws handshake: empty response");
      string status=lines[0];
      StringTrimRight(status);
      string parts[];
      if(StringSplit(status,' ',parts)<2 || StringFind(parts[0],"HTTP/")!=0 || parts[1]!="101")
         return Fail("ws handshake: unexpected status '"+StringSubstr(status,0,80)+"'");
      bool upgrade=false, connection=false;
      string accept="";
      for(int i=1; i<n; i++)
        {
         string l=lines[i];
         StringTrimRight(l);
         int c=StringFind(l,":");
         if(c<=0)
            continue;
         string k=StringSubstr(l,0,c);
         string v=StringSubstr(l,c+1);
         StringTrimLeft(k);
         StringTrimRight(k);
         StringTrimLeft(v);
         StringTrimRight(v);
         StringToLower(k);
         string lv=v;
         StringToLower(lv);
         if(k=="upgrade" && lv=="websocket")
            upgrade=true;
         else
            if(k=="connection" && StringFind(lv,"upgrade")>=0)
               connection=true;
            else
               if(k=="sec-websocket-accept")
                  accept=v;
               else
                  if(k=="sec-websocket-extensions" && v!="")
                     return Fail("ws handshake: server chose extensions '"+v+"' that were not offered");
        }
      if(!upgrade || !connection)
         return Fail("ws handshake: missing Upgrade/Connection headers");
      if(m_accept=="" || accept!=m_accept)
         return Fail("ws handshake: Sec-WebSocket-Accept mismatch (got '"+accept+"', want '"+m_accept+"')");
      ArrayRemove(m_rx,0,head_end+4);
      m_state=WS_OPEN;
      return true;
     }

   // Decodes complete frames in m_rx; data payloads go to out.
   bool              Decode(uchar &out[])
     {
      int total=ArraySize(m_rx);
      int pos=0;
      while(total-pos>=2)
        {
         int b0=m_rx[pos], b1=m_rx[pos+1];
         bool fin=(b0&0x80)!=0;
         int op=b0&0x0F;
         if((b0&0x70)!=0)
            return Fail("ws: reserved bits set (no extension was negotiated)");
         bool masked=(b1&0x80)!=0;
         ulong len=(ulong)(b1&0x7F);
         int hdr=2;
         if(len==126)
           {
            if(total-pos<4)
               break;
            len=((ulong)m_rx[pos+2]<<8)|(ulong)m_rx[pos+3];
            hdr=4;
           }
         else
            if(len==127)
              {
               if(total-pos<10)
                  break;
               len=0;
               for(int k=0; k<8; k++)
                  len=(len<<8)|(ulong)m_rx[pos+2+k];
               hdr=10;
              }
         if(len>WS_MAX_FRAME)
            return Fail(StringFormat("ws: frame of %I64d bytes exceeds %d",(long)len,WS_MAX_FRAME));
         int mk=pos+hdr;
         if(masked)
            hdr+=4;
         int plen=(int)len;
         if(total-pos<hdr+plen)
            break;
         int ps=pos+hdr;
         if(masked)
           {
            // RFC 6455 says servers must not mask; accept it anyway.
            for(int i=0; i<plen; i++)
               m_rx[ps+i]=(uchar)(m_rx[ps+i]^m_rx[mk+(i&3)]);
           }
         if(op>=0x8)
           {
            if(!fin || plen>125)
               return Fail("ws: bad control frame");
            if(op==WS_OP_CLOSE)
              {
               // Read the code and reason before echoing: a failed echo (the
               // server is already gone, as on nats-server shutdown) Drop()s,
               // which empties m_rx; reading it afterwards was "array out of
               // range" and stopped the EA.
               string why="ws: server closed the connection";
               if(plen>=2)
                  why=StringFormat("ws: server closed the connection (%d%s%s)",((int)m_rx[ps]<<8)|(int)m_rx[ps+1],
                                   plen>2 ? " " : "",plen>2 ? CharArrayToString(m_rx,ps+2,plen-2,CP_UTF8) : "");
               if(!m_close_sent)
                 {
                  uchar body[];
                  ArrayResize(body,0);
                  if(plen>=2)
                     BytesAppend(body,m_rx,ps,2); // echo the status code
                  SendFrame(WS_OP_CLOSE,body,ArraySize(body));
                 }
               m_err=why;
               Drop();
               return false;
              }
            if(op==WS_OP_PING)
              {
               uchar body[];
               ArrayResize(body,0);
               BytesAppend(body,m_rx,ps,plen);
               if(!SendFrame(WS_OP_PONG,body,plen))
                  return false;
              }
            else
               if(op!=WS_OP_PONG)
                  return Fail(StringFormat("ws: unknown control opcode %d",op));
           }
         else
           {
            if(op==WS_OP_CONT)
              {
               if(!m_in_message)
                  return Fail("ws: continuation frame without a message");
              }
            else
               if(op==WS_OP_TEXT || op==WS_OP_BINARY)
                 {
                  if(m_in_message)
                     return Fail("ws: new message inside a fragmented one");
                 }
               else
                  return Fail(StringFormat("ws: unknown opcode %d",op));
            m_in_message=!fin;
            BytesAppend(out,m_rx,ps,plen);
           }
         pos+=hdr+plen;
        }
      if(pos>0)
         ArrayRemove(m_rx,0,pos);
      return true;
     }

public:
                     CWsClient(void) : m_sock(INVALID_HANDLE), m_state(WS_CLOSED), m_hs_failed(false),
                     m_close_sent(false), m_in_message(false), m_err(""), m_accept(""), m_deadline(0) {}
                    ~CWsClient(void) { Drop(); }

   int               State(void) const { return m_state; }
   bool              IsOpen(void) const { return m_state==WS_OPEN; }
   bool              HandshakeFailed(void) const { return m_hs_failed; }
   string            Error(void) const { return m_err; }

   // TCP connect and send the opening handshake; the response is read in Pump().
   bool              Connect(const string host,const uint port,const string path,const uint timeout_ms)
     {
      Drop();
      m_hs_failed=false;
      m_close_sent=false;
      m_in_message=false;
      m_err="";
      string err="";
      m_sock=SockOpen(host,port,timeout_ms,err);
      if(m_sock==INVALID_HANDLE)
        {
         m_hs_failed=true;
         m_err=err;
         return false;
        }
      uchar nonce[];
      ArrayResize(nonce,16);
      for(int i=0; i<16; i++)
         nonce[i]=(uchar)(MathRand()&0xFF);
      string key=Base64(nonce);
      m_accept=AcceptFor(key);
      if(key=="" || m_accept=="")
         return Fail("ws handshake: CryptEncode failed");
      string req="GET "+path+" HTTP/1.1\r\n";
      req+="Host: "+host+":"+IntegerToString(port)+"\r\n";
      req+="Upgrade: websocket\r\n";
      req+="Connection: Upgrade\r\n";
      req+="Sec-WebSocket-Key: "+key+"\r\n";
      req+="Sec-WebSocket-Version: 13\r\n\r\n";
      uchar b[];
      int n=StrToBytes(req,b);
      if(!SockSendAll(m_sock,b,n,err))
         return Fail("ws handshake: "+err);
      m_state=WS_HANDSHAKE;
      m_deadline=GetTickCount64()+WS_HANDSHAKE_MS;
      return true;
     }

   // Reads what is available, finishes the handshake, decodes frames and
   // appends data payloads to out. False when the connection failed or closed.
   bool              Pump(uchar &out[])
     {
      if(m_state==WS_CLOSED)
         return false;
      string err="";
      if(SockReadAvail(m_sock,m_rx,err)<0)
         return Fail(m_state==WS_HANDSHAKE ? "ws handshake: "+err : "ws: "+err);
      if(m_state==WS_HANDSHAKE)
        {
         int total=ArraySize(m_rx);
         int he=FindHeadEnd(m_rx,0,total);
         if(he<0)
           {
            if(total>WS_MAX_HEAD)
               return Fail("ws handshake: response head too large");
            if(GetTickCount64()>m_deadline)
               return Fail("ws handshake: no response within timeout");
            return true;
           }
         if(!ParseHandshake(he))
            return false;
        }
      return Decode(out);
     }

   // Sends one masked frame (client frames are always masked, RFC 6455 5.3).
   bool              SendFrame(const int op,const uchar &data[],const int n)
     {
      if(m_sock==INVALID_HANDLE)
         return false;
      int hdr=2+4;
      if(n>65535)
         hdr+=8;
      else
         if(n>125)
            hdr+=2;
      uchar f[];
      ArrayResize(f,hdr+n);
      f[0]=(uchar)(0x80|(op&0x0F));
      int p=2;
      if(n>65535)
        {
         f[1]=(uchar)(0x80|127);
         ulong l=(ulong)n;
         for(int k=7; k>=0; k--)
           {
            f[p+k]=(uchar)(l&0xFF);
            l>>=8;
           }
         p+=8;
        }
      else
         if(n>125)
           {
            f[1]=(uchar)(0x80|126);
            f[2]=(uchar)((n>>8)&0xFF);
            f[3]=(uchar)(n&0xFF);
            p+=2;
           }
         else
            f[1]=(uchar)(0x80|n);
      uchar mask[4];
      for(int k=0; k<4; k++)
         mask[k]=(uchar)(MathRand()&0xFF);
      for(int k=0; k<4; k++)
         f[p+k]=mask[k];
      p+=4;
      for(int i=0; i<n; i++)
         f[p+i]=(uchar)(data[i]^mask[i&3]);
      string err="";
      if(!SockSendAll(m_sock,f,hdr+n,err))
        {
         m_err="ws: "+err;
         Drop();
         return false;
        }
      if(op==WS_OP_CLOSE)
         m_close_sent=true;
      return true;
     }

   bool              SendBinary(const uchar &data[],const int n)
     {
      if(m_state!=WS_OPEN)
         return false;
      return SendFrame(WS_OP_BINARY,data,n);
     }

   // Close handshake: send close (1000) and wait up to wait_ms for the
   // server's close frame, then close the socket.
   void              Close(const uint wait_ms)
     {
      if(m_state==WS_OPEN && !m_close_sent)
        {
         uchar body[2];
         body[0]=(uchar)(1000>>8);
         body[1]=(uchar)(1000&0xFF);
         if(SendFrame(WS_OP_CLOSE,body,2) && wait_ms>0)
           {
            ulong until=GetTickCount64()+wait_ms;
            uchar sink[];
            while(m_state==WS_OPEN && GetTickCount64()<until)
              {
               if(!Pump(sink))
                  break;
               ArrayResize(sink,0);
               Sleep(5);
              }
           }
        }
      Drop();
     }
  };

#endif // GOBRIDGE_WS_MQH

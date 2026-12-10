//+------------------------------------------------------------------+
//| Nats.mqh - NATS client protocol for the gomql5 bridge            |
//|                                                                  |
//| Speaks the NATS client protocol (INFO, CONNECT, PING/PONG, SUB,  |
//| UNSUB, PUB, MSG, +OK/-ERR) over a byte stream: a WebSocket       |
//| (Ws.mqh) or a plain TCP socket. Open() tries the WebSocket port  |
//| first and falls back to TCP when the WebSocket handshake fails   |
//| (docs/protocol.md, "NATS transport"). Everything after the TCP   |
//| connect is non-blocking: call Pump() from OnTimer, then drain    |
//| received messages with Next().                                   |
//| Payload sizes are UTF-8 byte counts, never MQL string lengths.   |
//| MIT License - https://github.com/condrove10/gomql5               |
//+------------------------------------------------------------------+
#ifndef GOBRIDGE_NATS_MQH
#define GOBRIDGE_NATS_MQH

#include <GoBridge/Ws.mqh>

#define NATS_MAX_CONTROL   4096     // longest protocol line accepted (nats-server's default max_control_line)
#define NATS_TIMEOUT_MS    5000     // per step: WebSocket handshake, INFO, first PONG
#define NATS_PING_MS       20000    // client PING interval while idle-safe
#define NATS_MAX_PINGS_OUT 3        // unanswered PINGs before the connection is dropped
#define NATS_DEFAULT_MAX_PAYLOAD 1048576

#define NATS_CLOSED    0
#define NATS_WS_HS     1 // WebSocket handshake in progress
#define NATS_WAIT_INFO 2
#define NATS_WAIT_PONG 3 // CONNECT + PING sent
#define NATS_READY     4

//+------------------------------------------------------------------+
//| Byte stream interface                                            |
//+------------------------------------------------------------------+
class CByteStream
  {
public:
   virtual          ~CByteStream(void) {}
   virtual bool      Open(const string host,const uint port,const uint timeout_ms) { return false; }
   // Appends received application bytes to out. False when the stream failed or closed.
   virtual bool      Pump(uchar &out[]) { return false; }
   virtual bool      Ready(void) { return false; }          // application data can flow
   virtual bool      HandshakeFailed(void) { return false; } // failed before Ready
   virtual bool      Send(uchar &data[],const int n) { return false; }
   virtual void      Close(const uint wait_ms) {}
   virtual string    Error(void) { return ""; }
   virtual string    Transport(void) { return ""; }
  };

class CTcpStream : public CByteStream
  {
private:
   int               m_sock;
   string            m_err;
public:
                     CTcpStream(void) : m_sock(INVALID_HANDLE), m_err("") {}
                    ~CTcpStream(void) { Close(0); }
   virtual bool      Open(const string host,const uint port,const uint timeout_ms)
     {
      Close(0);
      m_sock=SockOpen(host,port,timeout_ms,m_err);
      return m_sock!=INVALID_HANDLE;
     }
   virtual bool      Pump(uchar &out[])
     {
      if(m_sock==INVALID_HANDLE)
         return false;
      if(SockReadAvail(m_sock,out,m_err)<0)
        {
         Close(0);
         return false;
        }
      return true;
     }
   virtual bool      Ready(void) { return m_sock!=INVALID_HANDLE; }
   virtual bool      Send(uchar &data[],const int n)
     {
      if(m_sock==INVALID_HANDLE)
         return false;
      if(!SockSendAll(m_sock,data,n,m_err))
        {
         Close(0);
         return false;
        }
      return true;
     }
   virtual void      Close(const uint wait_ms)
     {
      if(m_sock!=INVALID_HANDLE)
         SocketClose(m_sock);
      m_sock=INVALID_HANDLE;
     }
   virtual string    Error(void) { return m_err; }
   virtual string    Transport(void) { return "nats-tcp"; }
  };

class CWsStream : public CByteStream
  {
private:
   CWsClient         m_ws;
public:
   virtual bool      Open(const string host,const uint port,const uint timeout_ms) { return m_ws.Connect(host,port,"/",timeout_ms); }
   virtual bool      Pump(uchar &out[]) { return m_ws.Pump(out); }
   virtual bool      Ready(void) { return m_ws.IsOpen(); }
   virtual bool      HandshakeFailed(void) { return m_ws.HandshakeFailed(); }
   virtual bool      Send(uchar &data[],const int n) { return m_ws.SendBinary(data,n); }
   virtual void      Close(const uint wait_ms) { m_ws.Close(wait_ms); }
   virtual string    Error(void) { return m_ws.Error(); }
   virtual string    Transport(void) { return "nats-ws"; }
  };

//+------------------------------------------------------------------+
//| NATS client                                                      |
//+------------------------------------------------------------------+
class CNatsClient
  {
private:
   CByteStream      *m_s;
   int               m_state;
   string            m_err;
   string            m_host;
   uint              m_ws_port;
   uint              m_tcp_port;
   uint              m_connect_ms;
   string            m_user;
   string            m_pass;
   string            m_name;
   string            m_version;
   long              m_max_payload;
   ulong             m_deadline;
   ulong             m_last_ping;
   int               m_pings_out;
   long              m_pongs;
   bool              m_just_ready;
   int               m_next_sid;
   uchar             m_in[];
   // received messages, drained by Next()
   string            m_q_subject[];
   string            m_q_reply[];
   string            m_q_data[];
   int               m_q_sid[];
   int               m_q_head;

   void              FreeStream(const uint wait_ms)
     {
      if(m_s!=NULL)
        {
         m_s.Close(wait_ms);
         delete m_s;
         m_s=NULL;
        }
     }

   bool              Lost(const string why)
     {
      m_err=why;
      FreeStream(0);
      m_state=NATS_CLOSED;
      ArrayResize(m_in,0);
      return false;
     }

   bool              OpenTcp(void)
     {
      FreeStream(0);
      m_s=new CTcpStream();
      if(!m_s.Open(m_host,m_tcp_port,m_connect_ms))
         return Lost("tcp: "+m_s.Error());
      m_state=NATS_WAIT_INFO;
      m_deadline=GetTickCount64()+NATS_TIMEOUT_MS;
      return true;
     }

   bool              SendStr(const string s)
     {
      uchar b[];
      int n=StrToBytes(s,b);
      return SendBytes(b,n);
     }

   bool              SendBytes(uchar &b[],const int n)
     {
      if(m_s==NULL || !m_s.Ready())
         return false;
      if(!m_s.Send(b,n))
         return Lost(m_s.Error());
      return true;
     }

   static string     JsonEsc(const string s)
     {
      string o="";
      int n=StringLen(s);
      for(int i=0; i<n; i++)
        {
         ushort c=StringGetCharacter(s,i);
         if(c=='"' || c=='\\')
            o+="\\"+ShortToString(c);
         else
            if(c<32)
               o+=StringFormat("\\u%04x",(int)c);
            else
               o+=ShortToString(c);
        }
      return o;
     }

   // Number value of "key" in a JSON object (INFO is nested, so no CFlatJson), or def.
   static long       JsonNumber(const string json,const string key,const long def)
     {
      int k=StringFind(json,"\""+key+"\"");
      if(k<0)
         return def;
      int i=k+StringLen(key)+2;
      int n=StringLen(json);
      while(i<n && (StringGetCharacter(json,i)==' ' || StringGetCharacter(json,i)==':'))
         i++;
      int st=i;
      while(i<n && StringGetCharacter(json,i)>='0' && StringGetCharacter(json,i)<='9')
         i++;
      if(i==st)
         return def;
      return StringToInteger(StringSubstr(json,st,i-st));
     }

   bool              SendConnect(void)
     {
      string c="CONNECT {\"verbose\":false,\"pedantic\":false";
      if(m_user!="")
         c+=",\"user\":\""+JsonEsc(m_user)+"\",\"pass\":\""+JsonEsc(m_pass)+"\"";
      c+=",\"name\":\""+JsonEsc(m_name)+"\",\"lang\":\"mql5\",\"version\":\""+JsonEsc(m_version)+"\"";
      c+=",\"protocol\":1,\"echo\":false,\"headers\":false,\"no_responders\":false}\r\nPING\r\n";
      m_pings_out=1;
      m_last_ping=GetTickCount64();
      return SendStr(c);
     }

   void              Enqueue(const string subject,const int sid,const string reply,const string data)
     {
      int n=ArraySize(m_q_subject);
      ArrayResize(m_q_subject,n+1,64);
      ArrayResize(m_q_reply,n+1,64);
      ArrayResize(m_q_data,n+1,64);
      ArrayResize(m_q_sid,n+1,64);
      m_q_subject[n]=subject;
      m_q_reply[n]=reply;
      m_q_data[n]=data;
      m_q_sid[n]=sid;
     }

   static int        FindCRLF(const uchar &b[],const int from,const int n)
     {
      for(int i=from; i+1<n; i++)
         if(b[i]=='\r' && b[i+1]=='\n')
            return i;
      return -1;
     }

   // Splits a protocol line on spaces/tabs, dropping empty fields.
   static int        Fields(const string line,string &f[])
     {
      ArrayResize(f,0);
      string t=line;
      StringReplace(t,"\t"," ");
      string raw[];
      int n=StringSplit(t,' ',raw);
      int k=0;
      for(int i=0; i<n; i++)
         if(raw[i]!="")
           {
            ArrayResize(f,k+1);
            f[k++]=raw[i];
           }
      return k;
     }

   // Handles every complete protocol line/message in m_in.
   bool              Parse(void)
     {
      int total=ArraySize(m_in);
      int pos=0;
      while(pos<total)
        {
         int eol=FindCRLF(m_in,pos,total);
         if(eol<0)
           {
            if(total-pos>NATS_MAX_CONTROL)
               return Lost("protocol line too long");
            break;
           }
         if(eol-pos>NATS_MAX_CONTROL)
            return Lost("protocol line too long");
         string line=eol>pos ? CharArrayToString(m_in,pos,eol-pos,CP_UTF8) : "";
         string op=StringSubstr(line,0,4);
         StringToUpper(op);
         if(op=="MSG " || op=="MSG\t")
           {
            string f[];
            int nf=Fields(line,f);
            if(nf!=4 && nf!=5)
               return Lost("bad MSG line: "+line);
            long nbytes=StringToInteger(f[nf-1]);
            if(nbytes<0 || nbytes>m_max_payload)
               return Lost("bad MSG size: "+line);
            int need=eol+2+(int)nbytes+2;
            if(total<need)
               break; // wait for the rest of the payload
            if(m_in[need-2]!='\r' || m_in[need-1]!='\n')
               return Lost("MSG payload not followed by CRLF");
            string data=nbytes>0 ? CharArrayToString(m_in,eol+2,(int)nbytes,CP_UTF8) : "";
            Enqueue(f[1],(int)StringToInteger(f[2]),nf==5 ? f[3] : "",data);
            pos=need;
            continue;
           }
         pos=eol+2;
         string up=line;
         StringToUpper(up);
         if(up=="PING")
           {
            if(!SendStr("PONG\r\n"))
               return false;
           }
         else
            if(up=="PONG")
              {
               m_pongs++;
               if(m_pings_out>0)
                  m_pings_out--;
               if(m_state==NATS_WAIT_PONG)
                 {
                  m_state=NATS_READY;
                  m_just_ready=true;
                 }
              }
            else
               if(up=="+OK")
                 {
                 }
               else
                  if(StringSubstr(up,0,4)=="-ERR")
                    {
                     string e=StringSubstr(line,4);
                     StringTrimLeft(e);
                     if(m_state!=NATS_READY)
                        return Lost("server: "+e);
                     // Permission errors keep the connection; fatal ones are
                     // followed by the server closing it.
                     PrintFormat("GoBridge: nats server error: %s",e);
                     m_err="server: "+e;
                    }
                  else
                     if(StringSubstr(up,0,5)=="INFO " || StringSubstr(up,0,5)=="INFO\t")
                       {
                        m_max_payload=JsonNumber(line,"max_payload",NATS_DEFAULT_MAX_PAYLOAD);
                        if(m_state==NATS_WAIT_INFO)
                          {
                           if(!SendConnect())
                              return false;
                           m_state=NATS_WAIT_PONG;
                           m_deadline=GetTickCount64()+NATS_TIMEOUT_MS;
                          }
                       }
                     else
                        return Lost("unexpected protocol line: "+StringSubstr(line,0,80));
         if(m_state==NATS_CLOSED)
            return false;
        }
      if(pos>0)
         ArrayRemove(m_in,0,pos);
      return true;
     }

public:
                     CNatsClient(void) : m_s(NULL), m_state(NATS_CLOSED), m_err(""), m_ws_port(0), m_tcp_port(0), m_connect_ms(3000),
                     m_max_payload(NATS_DEFAULT_MAX_PAYLOAD), m_deadline(0), m_last_ping(0), m_pings_out(0), m_pongs(0),
                     m_just_ready(false), m_next_sid(1), m_q_head(0) {}
                    ~CNatsClient(void) { FreeStream(0); }

   bool              Active(void) const { return m_state!=NATS_CLOSED; }
   bool              Ready(void) const { return m_state==NATS_READY; }
   string            Error(void) const { return m_err; }
   long              MaxPayload(void) const { return m_max_payload; }
   string            Transport(void) { return m_s==NULL ? "" : m_s.Transport(); }

   // True once after the connection became ready (INFO, CONNECT, PONG done).
   bool              TakeReady(void)
     {
      bool r=m_just_ready;
      m_just_ready=false;
      return r;
     }

   // Starts a connection: ws://host:ws_port, else nats://host:tcp_port.
   // connect_ms bounds each TCP connect. Returns false when neither could
   // even be connected.
   bool              Open(const string host,const uint ws_port,const uint tcp_port,const string user,const string pass,
                          const string name,const string version,const uint connect_ms=3000)
     {
      Close(false);
      m_host=host;
      m_ws_port=ws_port;
      m_tcp_port=tcp_port;
      m_connect_ms=connect_ms;
      m_user=user;
      m_pass=pass;
      m_name=name;
      m_version=version;
      m_err="";
      m_max_payload=NATS_DEFAULT_MAX_PAYLOAD;
      m_pings_out=0;
      m_just_ready=false;
      m_next_sid=1;
      ArrayResize(m_in,0);
      ArrayResize(m_q_subject,0);
      ArrayResize(m_q_reply,0);
      ArrayResize(m_q_data,0);
      ArrayResize(m_q_sid,0);
      m_q_head=0;
      if(ws_port>0)
        {
         m_s=new CWsStream();
         if(m_s.Open(host,ws_port,connect_ms))
           {
            m_state=NATS_WS_HS;
            m_deadline=GetTickCount64()+NATS_TIMEOUT_MS;
            return true;
           }
         PrintFormat("GoBridge: nats websocket unavailable (%s); falling back to nats://%s:%u",m_s.Error(),host,tcp_port);
        }
      return OpenTcp();
     }

   // Reads and handles everything available. False when the connection is lost
   // (Error() says why); call Open() again to reconnect.
   bool              Pump(void)
     {
      if(m_state==NATS_CLOSED || m_s==NULL)
         return false;
      if(!m_s.Pump(m_in))
        {
         if(m_state==NATS_WS_HS && m_s.HandshakeFailed())
           {
            PrintFormat("GoBridge: nats websocket handshake failed (%s); falling back to nats://%s:%u",m_s.Error(),m_host,m_tcp_port);
            return OpenTcp();
           }
         return Lost(m_s.Error()=="" ? "connection closed" : m_s.Error());
        }
      ulong now=GetTickCount64();
      if(m_state==NATS_WS_HS)
        {
         if(!m_s.Ready())
            return true; // the WebSocket enforces its own handshake timeout
         m_state=NATS_WAIT_INFO;
         m_deadline=now+NATS_TIMEOUT_MS;
        }
      if(!Parse())
         return false;
      if((m_state==NATS_WAIT_INFO || m_state==NATS_WAIT_PONG) && now>m_deadline)
         return Lost(m_state==NATS_WAIT_INFO ? "no INFO from server" : "no PONG after CONNECT");
      if(m_state==NATS_READY && now-m_last_ping>=NATS_PING_MS)
        {
         if(m_pings_out>=NATS_MAX_PINGS_OUT)
            return Lost("stale connection (no PONG)");
         m_last_ping=now;
         m_pings_out++;
         if(!SendStr("PING\r\n"))
            return false;
        }
      return true;
     }

   // Next received message, oldest first. False when there is none.
   bool              Next(string &subject,int &sid,string &reply,string &data)
     {
      int n=ArraySize(m_q_subject);
      if(m_q_head>=n)
        {
         if(n>0)
           {
            ArrayResize(m_q_subject,0);
            ArrayResize(m_q_reply,0);
            ArrayResize(m_q_data,0);
            ArrayResize(m_q_sid,0);
            m_q_head=0;
           }
         return false;
        }
      subject=m_q_subject[m_q_head];
      sid=m_q_sid[m_q_head];
      reply=m_q_reply[m_q_head];
      data=m_q_data[m_q_head];
      m_q_data[m_q_head]="";
      m_q_head++;
      return true;
     }

   // SUB; returns the sid, or 0 on failure.
   int               Subscribe(const string subject)
     {
      if(m_state!=NATS_READY)
         return 0;
      int sid=m_next_sid++;
      if(!SendStr("SUB "+subject+" "+IntegerToString(sid)+"\r\n"))
         return 0;
      return sid;
     }

   bool              Unsubscribe(const int sid)
     {
      if(m_state!=NATS_READY)
         return false;
      return SendStr("UNSUB "+IntegerToString(sid)+"\r\n");
     }

   // PUB with an optional reply subject. The size check uses UTF-8 bytes. A
   // payload over the server's max_payload is refused (m_err says so) and the
   // connection stays up.
   bool              Publish(const string subject,const string reply,const string payload)
     {
      if(m_state!=NATS_READY)
         return false;
      uchar body[];
      int n=StrToBytes(payload,body);
      if(n>m_max_payload)
        {
         m_err=StringFormat("payload of %d bytes exceeds the server's max_payload %I64d",n,m_max_payload);
         return false;
        }
      string head="PUB "+subject+(reply!="" ? " "+reply : "")+" "+IntegerToString(n)+"\r\n";
      uchar hb[];
      int hn=StrToBytes(head,hb);
      uchar msg[];
      ArrayResize(msg,hn+n+2);
      ArrayCopy(msg,hb,0,0,hn);
      if(n>0)
         ArrayCopy(msg,body,hn,0,n);
      msg[hn+n]='\r';
      msg[hn+n+1]='\n';
      return SendBytes(msg,hn+n+2);
     }

   // Sends PING and waits (blocking, up to timeout_ms) for its PONG, so that
   // everything published before has reached the server. For shutdown.
   bool              Flush(const uint timeout_ms)
     {
      if(m_state!=NATS_READY)
         return false;
      long want=m_pongs+1;
      m_pings_out++;
      if(!SendStr("PING\r\n"))
         return false;
      ulong until=GetTickCount64()+timeout_ms;
      while(GetTickCount64()<until)
        {
         if(!Pump())
            return false;
         if(m_pongs>=want)
            return true;
         Sleep(5);
        }
      return false;
     }

   // Closes the connection; graceful runs the WebSocket close handshake.
   void              Close(const bool graceful)
     {
      FreeStream(graceful ? 1000 : 0);
      m_state=NATS_CLOSED;
      ArrayResize(m_in,0);
     }
  };

#endif // GOBRIDGE_NATS_MQH

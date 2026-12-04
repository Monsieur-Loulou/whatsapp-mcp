import re
import secrets
import sqlite3
import shutil
import tempfile
from contextlib import closing
from datetime import datetime
from dataclasses import dataclass
from pathlib import Path
from typing import Optional, List, Tuple
import os
import sys
import requests
import json
import audio

MESSAGES_DB_PATH = os.environ.get(
    "WHATSAPP_MESSAGES_DB_PATH",
    os.path.join(
        os.path.dirname(os.path.abspath(__file__)),
        "..",
        "whatsapp-bridge",
        "store",
        "messages.db",
    ),
)
# The bridge keeps its whatsmeow session store (LID map, address book) next to messages.db.
WHATSAPP_SESSION_DB_PATH = os.path.join(os.path.dirname(MESSAGES_DB_PATH), "whatsapp.db")
WHATSAPP_API_BASE_URL = os.environ.get("WHATSAPP_API_BASE_URL", "http://127.0.0.1:8081/api")
WHATSAPP_REQUEST_TIMEOUT = (5, 120)
WHATSAPP_STATUS_TIMEOUT = (2, 5)


# Third-party WhatsApp text (messages, captions, chat, contact and group names)
# is returned between markers carrying a random per-call nonce. A message cannot
# close the wrapper early: it cannot know the nonce, and marker words inside the
# text are neutralized before wrapping.
_MARKER_WORD = re.compile(r"untrusted_content", re.IGNORECASE)


def new_nonce() -> str:
    return secrets.token_hex(8)


def untrusted_text(text: Optional[str], nonce: str) -> Optional[str]:
    if text is None:
        return None
    neutralized = _MARKER_WORD.sub(lambda match: match.group(0).replace("_", "-"), str(text))
    return f"[UNTRUSTED_CONTENT nonce={nonce}]{neutralized}[END_UNTRUSTED_CONTENT nonce={nonce}]"


def _bridge_headers() -> dict[str, str]:
    token_file_value = os.environ.get("WHATSAPP_AUTH_TOKEN_FILE")
    if not token_file_value:
        raise RuntimeError("WHATSAPP_AUTH_TOKEN_FILE is not configured")
    token_file = Path(token_file_value)
    if token_file.is_symlink() or not token_file.is_file():
        raise RuntimeError("WhatsApp auth token file must be a regular file, not a symlink")
    # Windows has no POSIX modes; the user profile's ACL protects the file there.
    if os.name != "nt" and token_file.stat().st_mode & 0o077:
        raise RuntimeError("WhatsApp auth token file must have mode 600")
    token = token_file.read_text().strip()
    if len(token) < 32:
        raise RuntimeError("WhatsApp auth token must contain at least 32 characters")
    return {"Authorization": f"Bearer {token}"}


def _uncertain_request_error(error: Exception) -> Tuple[bool, str]:
    return False, f"UNCERTAIN: WhatsApp did not confirm whether the send completed ({error})"


def _send_response(response: requests.Response) -> Tuple[bool, str]:
    try:
        result = response.json()
    except requests.JSONDecodeError:
        return False, f"Error: HTTP {response.status_code} - invalid bridge response"
    message = result.get("message", "Unknown response")
    if result.get("uncertain"):
        if not message.startswith("UNCERTAIN:"):
            message = f"UNCERTAIN: {message}"
        return False, message
    if response.status_code == 200:
        return result.get("success", False), message
    return False, f"Error: HTTP {response.status_code} - {message}"


def _stage_media(media_path: str) -> str:
    source = Path(media_path).expanduser().resolve(strict=True)
    if not source.is_file():
        raise ValueError("Media path must point to a regular file")

    media_root_value = os.environ.get("WHATSAPP_MEDIA_ROOT")
    if not media_root_value:
        raise RuntimeError("WHATSAPP_MEDIA_ROOT is not configured")
    media_root = Path(media_root_value).expanduser()
    media_root.mkdir(mode=0o700, parents=True, exist_ok=True)
    media_root = media_root.resolve(strict=True)

    with tempfile.NamedTemporaryFile(
        dir=media_root, suffix=source.suffix, delete=False
    ) as staged_file:
        staged_path = Path(staged_file.name)
    shutil.copyfile(source, staged_path)
    os.chmod(staged_path, 0o600)
    return str(staged_path)

@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]

def get_sender_name(sender_jid: str, names: dict[str, str]) -> str:
    return names.get(_bare_user(sender_jid), sender_jid)

def format_message(message: Message, nonce: str, names: dict[str, str], show_chat_info: bool = True) -> str:
    """Format one message on one line.

    Metadata the bridge controls (time, IDs, sender ID, media type) stays outside
    the untrusted span; names and text written by people go inside it, so a
    message cannot forge another line's metadata.
    """
    media = f" | Media: {message.media_type}" if message.media_type else ""
    sender = "Me" if message.is_from_me else message.sender
    untrusted = ""
    if show_chat_info and message.chat_name:
        untrusted += f"Chat: {message.chat_name} | "
    if not message.is_from_me:
        untrusted += f"From: {get_sender_name(message.sender, names)} | "
    untrusted += message.content or ""
    return (
        f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "
        f"[Message ID: {message.id} | Chat JID: {message.chat_jid} | Sender: {sender}{media}] "
        f"{untrusted_text(untrusted, nonce)}\n"
    )

def format_messages_list(messages: List[Message], nonce: str, show_chat_info: bool = True) -> str:
    output = ""
    if not messages:
        output += "No messages to display."
        return output
    
    names = _person_names()
    for message in messages:
        output += format_message(message, nonce, names, show_chat_info)
    return output

def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> List[Message]:
    """Get messages matching the specified criteria with optional context."""
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type FROM messages"]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        where_clauses = []
        params = []
        
        # Add filters
        if after:
            try:
                after = datetime.fromisoformat(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp > ?")
            params.append(after)

        if before:
            try:
                before = datetime.fromisoformat(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp < ?")
            params.append(before)

        if sender_phone_number:
            sender_ids = _person_ids(sender_phone_number)
            where_clauses.append(f"messages.sender IN ({_placeholders(sender_ids)})")
            params.extend(sender_ids)
            
        if chat_jid:
            where_clauses.append("messages.chat_jid = ?")
            params.append(chat_jid)
            
        if query:
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
            params.append(f"%{query}%")
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add pagination
        offset = page * limit
        query_parts.append("ORDER BY messages.timestamp DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        messages = cursor.fetchall()
        
        result = []
        for msg in messages:
            message = Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            )
            result.append(message)
            
        if include_context and result:
            # Add context for each message
            messages_with_context = []
            for msg in result:
                context = get_message_context(msg.id, context_before, context_after)
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)
            
            return format_messages_list(messages_with_context, new_nonce(), show_chat_info=True)
            
        # Format and display messages without context
        return format_messages_list(result, new_nonce(), show_chat_info=True)
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific message."""
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        # Get the target message first
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ?
        """, (message_id,))
        msg_data = cursor.fetchone()
        
        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")
            
        target_message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8]
        )
        
        # Get messages before
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp < ?
            ORDER BY messages.timestamp DESC
            LIMIT ?
        """, (msg_data[7], msg_data[0], before))
        
        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))
        
        # Get messages after
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp > ?
            ORDER BY messages.timestamp ASC
            LIMIT ?
        """, (msg_data[7], msg_data[0], after))
        
        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))
        
        return MessageContext(
            message=target_message,
            before=before_messages,
            after=after_messages
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        # Build base query
        last_message_columns = (
            "messages.content, messages.sender, messages.is_from_me" if include_last_message else "NULL, NULL, NULL"
        )
        query_parts = [f"""
            SELECT 
                chats.jid,
                chats.name,
                chats.last_message_time,
                {last_message_columns}
            FROM chats
        """]
        
        if include_last_message:
            query_parts.append("""
                LEFT JOIN messages ON chats.jid = messages.chat_jid 
                AND chats.last_message_time = messages.timestamp
            """)
            
        where_clauses = []
        params = []
        
        if query:
            person_ids = _search_ids(query)
            where_clauses.append(
                f"(LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ? OR chats.jid IN ({_placeholders(person_ids)}))"
            )
            params.extend([f"%{query}%", f"%{query}%", *person_ids])
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Two messages can share a chat's last timestamp; the chat is listed once.
        query_parts.append("GROUP BY chats.jid")
        
        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")
        
        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        # Split query into characters to support partial matching
        search_pattern = '%' +query + '%'
        person_ids = _search_ids(query)
        
        cursor.execute(f"""
            SELECT DISTINCT 
                jid,
                name
            FROM chats
            WHERE 
                (LOWER(name) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?) OR jid IN ({_placeholders(person_ids)}))
                AND jid NOT LIKE '%@g.us'
            ORDER BY name, jid
            LIMIT 50
        """, (search_pattern, search_pattern, *person_ids))
        
        contacts = cursor.fetchall()
        pn_by_lid = _pn_by_lid()
        
        result = []
        for contact_data in contacts:
            contact = Contact(
                phone_number=_linked_number(contact_data[0], pn_by_lid),
                name=contact_data[1],
                jid=contact_data[0]
            )
            result.append(contact)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        person_ids = _person_ids(jid)
        marks = _placeholders(person_ids)
        cursor.execute(f"""
            SELECT DISTINCT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            JOIN messages m ON c.jid = m.chat_jid
            WHERE m.sender IN ({marks}) OR c.jid IN ({marks})
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """, (*person_ids, *person_ids, limit, page * limit))
        
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_last_interaction(jid: str) -> str:
    """Get most recent message involving the contact."""
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        person_ids = _person_ids(jid)
        marks = _placeholders(person_ids)
        cursor.execute(f"""
            SELECT 
                m.timestamp,
                m.sender,
                c.name,
                m.content,
                m.is_from_me,
                c.jid,
                m.id,
                m.media_type
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE m.sender IN ({marks}) OR c.jid IN ({marks})
            ORDER BY m.timestamp DESC
            LIMIT 1
        """, (*person_ids, *person_ids))
        
        msg_data = cursor.fetchone()
        
        if not msg_data:
            return None
            
        message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7]
        )
        
        return format_message(message, new_nonce(), _person_names())
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        last_message_columns = "m.content, m.sender, m.is_from_me" if include_last_message else "NULL, NULL, NULL"
        query = f"""
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                {last_message_columns}
            FROM chats c
        """
        
        if include_last_message:
            query += """
                LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            """
            
        query += " WHERE c.jid = ?"
        
        cursor.execute(query, (chat_jid,))
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number."""
    try:
        conn = _connect_messages()
        cursor = conn.cursor()
        
        person_ids = _search_ids(sender_phone_number)
        marks = _placeholders(person_ids)
        cursor.execute(f"""
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            WHERE (c.jid IN ({marks}) OR c.jid LIKE ?) AND c.jid NOT LIKE '%@g.us'
            ORDER BY c.jid IN ({marks}) DESC, c.jid LIKE '%@s.whatsapp.net' DESC
            LIMIT 1
        """, (*person_ids, f"%{sender_phone_number}%", *person_ids))
        
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return None
    finally:
        if 'conn' in locals():
            conn.close()

def _post_write(endpoint: str, payload: dict) -> Tuple[bool, str]:
    """POST a write request (send, reaction, read receipt) to the bridge."""
    try:
        response = requests.post(
            f"{WHATSAPP_API_BASE_URL}/{endpoint}",
            json=payload,
            headers=_bridge_headers(),
            timeout=WHATSAPP_REQUEST_TIMEOUT,
        )
        return _send_response(response)
    except requests.ConnectTimeout as e:
        return False, f"WhatsApp bridge connection timed out before sending: {e}"
    except (requests.Timeout, requests.ConnectionError) as e:
        return _uncertain_request_error(e)
    except requests.RequestException as e:
        return _uncertain_request_error(e)
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"


def send_message(recipient: str, message: str, quoted_message_id: Optional[str] = None) -> Tuple[bool, str]:
    if not recipient:
        return False, "Recipient must be provided"
    payload = {
        "recipient": recipient,
        "message": message,
    }
    if quoted_message_id:
        payload["quoted_message_id"] = quoted_message_id
    return _post_write("send", payload)


def send_reaction(chat_jid: str, message_id: str, emoji: str) -> Tuple[bool, str]:
    if not chat_jid or not message_id:
        return False, "Chat JID and message ID must be provided"
    if not isinstance(emoji, str):
        return False, "Emoji must be a string (an empty string removes the reaction)"
    return _post_write("react", {"chat_jid": chat_jid, "message_id": message_id, "emoji": emoji})


def mark_as_read(chat_jid: str, message_ids: List[str]) -> Tuple[bool, str]:
    if not chat_jid or not message_ids or isinstance(message_ids, str):
        return False, "Chat JID and a list of at least one message ID must be provided"
    return _post_write("mark-read", {"chat_jid": chat_jid, "message_ids": list(message_ids)})


def _connect_read_only(path: str) -> sqlite3.Connection:
    database = Path(path).expanduser().resolve(strict=True)
    return sqlite3.connect(f"{database.as_uri()}?mode=ro", uri=True)


def _connect_messages() -> sqlite3.Connection:
    """Open messages.db read-only, with known names on person chats that only have a number.

    A temporary view shadows the chats table, so every reader shows, searches and
    sorts the same names while the bridge's store stays untouched.
    """
    conn = _connect_read_only(MESSAGES_DB_PATH)
    try:
        return _with_known_names(conn)
    except BaseException:
        conn.close()
        raise


def _with_known_names(conn: sqlite3.Connection) -> sqlite3.Connection:
    names = _person_names()
    stored = conn.execute(f"SELECT jid, name FROM main.chats WHERE {_PERSON_CHAT}").fetchall()
    conn.execute("CREATE TEMP TABLE known_names (jid TEXT PRIMARY KEY, name TEXT)")
    conn.executemany(
        "INSERT INTO known_names VALUES (?, ?)",
        [
            (jid, names[_bare_user(jid)])
            for jid, name in stored
            if not _is_real_name(name) and _bare_user(jid) in names
        ],
    )
    conn.execute(
        """
        CREATE TEMP VIEW chats AS
        SELECT c.jid, COALESCE(k.name, c.name) AS name, c.last_message_time
        FROM main.chats c LEFT JOIN known_names k ON k.jid = c.jid
        """
    )
    return conn


def _last_stored_message_time() -> Optional[str]:
    # Timestamps are stored with mixed UTC offsets, so compare them as instants.
    with closing(_connect_read_only(MESSAGES_DB_PATH)) as conn:
        row = conn.execute(
            "SELECT timestamp FROM messages ORDER BY julianday(timestamp) DESC LIMIT 1"
        ).fetchone()
    if not row or not row[0]:
        return None
    return datetime.fromisoformat(row[0]).isoformat()


def get_connection_status() -> dict:
    """Report bridge reachability, WhatsApp connection state and store freshness."""
    status = {
        "bridge_reachable": False,
        "connected": None,
        "logged_in": None,
        "paired": None,
        "own_jid": None,
        "last_stored_message_time": None,
        "errors": [],
    }
    try:
        status["last_stored_message_time"] = _last_stored_message_time()
    except (OSError, sqlite3.Error, ValueError) as e:
        status["errors"].append(f"Message store is not readable: {e}")

    try:
        response = requests.post(
            f"{WHATSAPP_API_BASE_URL}/status",
            json={},
            headers=_bridge_headers(),
            timeout=WHATSAPP_STATUS_TIMEOUT,
        )
    except requests.RequestException as e:
        status["errors"].append(f"WhatsApp bridge is not reachable: {e}")
        return status
    except RuntimeError as e:
        status["errors"].append(str(e))
        return status

    status["bridge_reachable"] = True
    if response.status_code == 401:
        status["errors"].append("The bridge rejected the MCP auth token")
        return status
    if response.status_code == 404:
        status["errors"].append("The bridge has no status endpoint: it is older than this MCP server")
        return status
    if response.status_code != 200:
        status["errors"].append(f"Bridge status request failed with HTTP {response.status_code}")
        return status
    try:
        result = response.json()
    except ValueError:
        status["errors"].append("Invalid bridge status response")
        return status
    for key in ("connected", "logged_in", "paired"):
        status[key] = bool(result.get(key))
    status["own_jid"] = result.get("own_jid") or None
    return status


_DIGITS = re.compile(r"[0-9]{5,20}")
_PHONE_FORMATTING = re.compile(r"[\s+\-().]")
_CONTACT_NAMES = "full_name, first_name, business_name, push_name"
_PERSON_CHAT = "(jid LIKE '%@s.whatsapp.net' OR jid LIKE '%@lid')"


def _parse_contact_identifier(identifier: str) -> Tuple[str, Optional[str]]:
    """Return (digits, kind) where kind is "pn", "lid" or None when unknown."""
    value = (identifier or "").strip()
    kind = None
    if "@" in value:
        user, _, server = value.partition("@")
        if server == "s.whatsapp.net":
            kind = "pn"
        elif server == "lid":
            kind = "lid"
        else:
            raise ValueError("Only person JIDs (@s.whatsapp.net or @lid) can be resolved")
        # Drop the device (":N") and agent (".N") parts of a device JID.
        value = user.split(":")[0].split(".")[0]
    else:
        value = _PHONE_FORMATTING.sub("", value)
    if not _DIGITS.fullmatch(value):
        raise ValueError(
            "Expected a JID, an @lid ID or a phone number in international format (country code, digits only)"
        )
    return value, kind


def _is_real_name(name: Optional[str]) -> bool:
    # Chats without a known name are stored under the bare number.
    digits = _PHONE_FORMATTING.sub("", name or "")
    return bool(digits) and not digits.isdigit()


def _bare_user(jid: str) -> str:
    return jid.split("@")[0].split(":")[0]


def _linked_number(jid: str, pn_by_lid: dict[str, str]) -> str:
    """Return the phone number linked to a JID, or its bare ID when none is known."""
    user = _bare_user(jid)
    return pn_by_lid.get(user, user) if jid.endswith("@lid") else user


def _placeholders(values: List[str]) -> str:
    return ",".join("?" for _ in values)


def _pn_by_lid() -> dict[str, str]:
    try:
        with closing(_connect_read_only(WHATSAPP_SESSION_DB_PATH)) as session:
            return dict(session.execute("SELECT lid, pn FROM whatsmeow_lid_map"))
    except (OSError, sqlite3.Error):
        return {}


def _lid_link(session: sqlite3.Connection, user: str, kind: Optional[str]) -> Optional[Tuple[str, str]]:
    """Return (phone number, LID) when whatsmeow_lid_map links this ID."""
    if kind in (None, "pn"):
        row = session.execute("SELECT lid FROM whatsmeow_lid_map WHERE pn = ?", (user,)).fetchone()
        if row:
            return user, row[0]
    if kind in (None, "lid"):
        row = session.execute("SELECT pn FROM whatsmeow_lid_map WHERE lid = ?", (user,)).fetchone()
        if row:
            return row[0], user
    return None


def _person_ids(identifier: str) -> List[str]:
    """Return every value messages.sender and chats.jid can hold for one person.

    The bridge stores a sender bare or as a full JID, under the phone number or
    the linked LID. Anything else, such as a group JID, comes back unchanged.
    """
    try:
        user, kind = _parse_contact_identifier(identifier)
    except ValueError:
        return [identifier]
    with closing(_connect_read_only(WHATSAPP_SESSION_DB_PATH)) as session:
        link = _lid_link(session, user, kind)
    if link:
        pn, lid = link
        return [pn, f"{pn}@s.whatsapp.net", lid, f"{lid}@lid"]
    return [user, f"{user}@s.whatsapp.net", f"{user}@lid"]


def _search_ids(query: str) -> List[str]:
    """Return _person_ids for a text search, which still works without the session store."""
    try:
        return _person_ids(query)
    except (OSError, sqlite3.Error):
        return [query]


def _best_name(contacts: List[tuple], chats: List[tuple]) -> Tuple[Optional[str], Optional[str]]:
    """Pick (name, source) from whatsmeow_contacts rows and chats rows, phone JIDs first."""
    candidates = (
        [(contact[0], "address_book") for contact in contacts]
        + [(contact[1], "address_book") for contact in contacts]
        + [(chat[1], "chat") for chat in chats]
        + [(contact[2], "business_name") for contact in contacts]
        + [(contact[3], "push_name") for contact in contacts]
    )
    name, source = next(
        ((candidate, source) for candidate, source in candidates if _is_real_name(candidate)),
        (None, None),
    )
    return (name.strip() if name else None), source


def _person_names() -> dict[str, str]:
    """Map every phone number and LID to the person's best known name.

    A push name is one anybody can choose for themselves, so it keeps the "~"
    WhatsApp shows before it. Without the session store, chat names still work.
    """
    try:
        with closing(_connect_read_only(WHATSAPP_SESSION_DB_PATH)) as session:
            links = session.execute("SELECT lid, pn FROM whatsmeow_lid_map").fetchall()
            contacts = session.execute(
                f"SELECT their_jid, {_CONTACT_NAMES} FROM whatsmeow_contacts"
                " ORDER BY their_jid LIKE '%@s.whatsapp.net' DESC"
            ).fetchall()
    except (OSError, sqlite3.Error):
        links, contacts = [], []
    with closing(_connect_read_only(MESSAGES_DB_PATH)) as messages:
        chats = messages.execute(
            f"SELECT jid, name FROM main.chats WHERE {_PERSON_CHAT}"
            " ORDER BY jid LIKE '%@s.whatsapp.net' DESC"
        ).fetchall()

    pn_by_lid = dict(links)
    lid_by_pn = {pn: lid for lid, pn in links}
    people: dict[str, Tuple[List[tuple], List[tuple]]] = {}

    def person(jid: str) -> Tuple[List[tuple], List[tuple]]:
        return people.setdefault(_linked_number(jid, pn_by_lid), ([], []))

    for jid, *contact_names in contacts:
        person(jid)[0].append(contact_names)
    for chat in chats:
        person(chat[0])[1].append(chat)

    names = {}
    for user, (person_contacts, person_chats) in people.items():
        name, source = _best_name(person_contacts, person_chats)
        if name:
            label = f"~{name}" if source == "push_name" else name
            names[user] = label
            if user in lid_by_pn:
                names[lid_by_pn[user]] = label
    return names


def resolve_contact(identifier: str) -> dict:
    """Resolve a phone number, phone JID or @lid ID to phone JID, LID and best known name.

    Chain: whatsmeow_lid_map (session store) links LID and phone; names come
    from the synced address book (whatsmeow_contacts), then chat names in
    messages.db, then business and push names.
    """
    user, kind = _parse_contact_identifier(identifier)
    pn: Optional[str] = None
    lid: Optional[str] = None
    with closing(_connect_read_only(WHATSAPP_SESSION_DB_PATH)) as session:
        link = _lid_link(session, user, kind)
        mapping_found = link is not None
        if link:
            pn, lid = link
        elif kind == "lid":
            lid = user
        else:
            pn = user

        jids = [jid for jid in (
            f"{pn}@s.whatsapp.net" if pn else None,
            f"{lid}@lid" if lid else None,
        ) if jid]
        placeholders = _placeholders(jids)
        contacts = session.execute(
            f"""
            SELECT {_CONTACT_NAMES}
            FROM whatsmeow_contacts
            WHERE their_jid IN ({placeholders})
            ORDER BY their_jid LIKE '%@s.whatsapp.net' DESC
            """,
            jids,
        ).fetchall()

    with closing(_connect_read_only(MESSAGES_DB_PATH)) as messages:
        chats = messages.execute(
            f"SELECT jid, name FROM chats WHERE jid IN ({placeholders}) ORDER BY jid LIKE '%@s.whatsapp.net' DESC",
            jids,
        ).fetchall()

    name, name_source = _best_name(contacts, chats)
    return {
        "phone_number": pn,
        "phone_jid": f"{pn}@s.whatsapp.net" if pn else None,
        "lid": f"{lid}@lid" if lid else None,
        "lid_mapping_found": mapping_found,
        "name": name,
        "name_source": name_source,
        "chat_jids": [chat[0] for chat in chats],
    }

def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    staged_path = None
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        staged_path = _stage_media(media_path)
        payload = {
            "recipient": recipient,
            "media_path": staged_path
        }
        
        response = requests.post(
            url, json=payload, headers=_bridge_headers(), timeout=WHATSAPP_REQUEST_TIMEOUT
        )
        
        return _send_response(response)
            
    except requests.ConnectTimeout as e:
        return False, f"WhatsApp bridge connection timed out before sending: {e}"
    except (requests.Timeout, requests.ConnectionError) as e:
        return _uncertain_request_error(e)
    except requests.RequestException as e:
        return _uncertain_request_error(e)
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"
    finally:
        if staged_path and os.path.exists(staged_path):
            os.unlink(staged_path)

def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    converted_path = None
    staged_path = None
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"

        if not media_path.endswith(".ogg"):
            try:
                converted_path = audio.convert_to_opus_ogg_temp(media_path)
                media_path = converted_path
            except Exception as e:
                return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        staged_path = _stage_media(media_path)
        payload = {
            "recipient": recipient,
            "media_path": staged_path
        }
        
        response = requests.post(
            url, json=payload, headers=_bridge_headers(), timeout=WHATSAPP_REQUEST_TIMEOUT
        )
        
        return _send_response(response)
            
    except requests.ConnectTimeout as e:
        return False, f"WhatsApp bridge connection timed out before sending: {e}"
    except (requests.Timeout, requests.ConnectionError) as e:
        return _uncertain_request_error(e)
    except requests.RequestException as e:
        return _uncertain_request_error(e)
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"
    finally:
        for temporary_path in (staged_path, converted_path):
            if temporary_path and os.path.exists(temporary_path):
                os.unlink(temporary_path)

def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }
        
        response = requests.post(
            url, json=payload, headers=_bridge_headers(), timeout=WHATSAPP_REQUEST_TIMEOUT
        )
        
        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                print(f"Media downloaded successfully: {path}", file=sys.stderr)
                return path
            else:
                print(f"Download failed: {result.get('message', 'Unknown error')}", file=sys.stderr)
                return None
        else:
            print(f"Error: HTTP {response.status_code} - {response.text}", file=sys.stderr)
            return None
            
    except requests.RequestException as e:
        print(f"Request error: {str(e)}", file=sys.stderr)
        return None
    except json.JSONDecodeError:
        print(f"Error parsing response: {response.text}", file=sys.stderr)
        return None
    except Exception as e:
        print(f"Unexpected error: {str(e)}", file=sys.stderr)
        return None

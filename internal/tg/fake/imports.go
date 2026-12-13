package fake

import (
	"cmp"
	"context"
	"io"
	"os"
	"slices"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

var _ tg.ImportStorage = (*Storage)(nil)

type importKey struct {
	account       tg.AccountID
	chat, message int64
}
type importSource struct {
	file  tg.ImportFile
	data  []byte
	inbox bool
}

func (s *Storage) SetDialogs(account tg.AccountID, dialogs []tg.ImportDialog) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialogs[account] = slices.Clone(dialogs)
}

func (s *Storage) AddChatFile(account tg.AccountID, file tg.ImportFile, data []byte) {
	s.addImport(account, file, data, false)
}

func (s *Storage) PushBotInbox(account tg.AccountID, file tg.ImportFile, data []byte) {
	s.addImport(account, file, data, true)
}

func (s *Storage) addImport(account tg.AccountID, file tg.ImportFile, data []byte, inbox bool) {
	if file.Date == 0 {
		file.Date = time.Now().Unix()
	}
	file.Size = int64(len(data))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.imports[importKey{account, file.ChatID, file.MessageID}] = importSource{file, slices.Clone(data), inbox}
}

func (s *Storage) ListDialogs(ctx context.Context, account tg.AccountID, limit int) ([]tg.ImportDialog, error) {
	if err := s.begin(ctx, "ListDialogs"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.dialogs[account]
	return slices.Clone(d[:min(len(d), max(0, limit))]), nil
}

func (s *Storage) ListChatFiles(ctx context.Context, account tg.AccountID, chatID, accessHash, offset int64, limit int) ([]tg.ImportFile, error) {
	if err := s.begin(ctx, "ListChatFiles"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var files []tg.ImportFile
	for k, src := range s.imports {
		if k.account == account && k.chat == chatID && src.file.AccessHash == accessHash && (offset == 0 || k.message < offset) {
			files = append(files, src.file)
		}
	}
	slices.SortFunc(files, func(a, b tg.ImportFile) int { return cmp.Compare(b.MessageID, a.MessageID) })
	return files[:min(len(files), max(0, limit))], nil
}

func (s *Storage) PollBotInbox(ctx context.Context, account tg.AccountID, sinceUnix int64) ([]tg.ImportFile, error) {
	if err := s.begin(ctx, "PollBotInbox"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var files []tg.ImportFile
	for k, src := range s.imports {
		if k.account == account && src.inbox && src.file.Date >= sinceUnix {
			files = append(files, src.file)
		}
	}
	slices.SortFunc(files, func(a, b tg.ImportFile) int {
		return cmp.Or(cmp.Compare(a.Date, b.Date), cmp.Compare(a.MessageID, b.MessageID), cmp.Compare(a.ChatID, b.ChatID))
	})
	return files, nil
}

func (s *Storage) importSource(account tg.AccountID, file tg.ImportFile) (importSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src, ok := s.imports[importKey{account, file.ChatID, file.MessageID}]
	if !ok || src.file.Size != file.Size || src.file.AccessHash != file.AccessHash {
		return importSource{}, tg.ErrNotFound
	}
	return src, nil
}

func (s *Storage) ReadImportFile(ctx context.Context, account tg.AccountID, file tg.ImportFile, dst io.Writer) error {
	if err := s.begin(ctx, "ReadImportFile"); err != nil {
		return err
	}
	src, err := s.importSource(account, file)
	if err != nil {
		return err
	}
	n, err := dst.Write(src.data)
	s.mu.Lock()
	s.down[account] += int64(n)
	s.mu.Unlock()
	if n != len(src.data) && err == nil {
		return io.ErrShortWrite
	}
	return err
}

func (s *Storage) CopyImportFile(ctx context.Context, account tg.AccountID, file tg.ImportFile, target tg.ChannelRef, caption string) (tg.MessageRef, error) {
	if err := s.begin(ctx, "CopyImportFile"); err != nil {
		return tg.MessageRef{}, err
	}
	src, err := s.importSource(account, file)
	if err != nil {
		return tg.MessageRef{}, err
	}
	s.mu.Lock()
	s.st.LastDocID++
	doc := s.st.LastDocID
	if s.opts.Dir == "" {
		s.blobs[doc] = src.data
	} else {
		s.mu.Unlock()
		if err := os.WriteFile(s.docPath(doc), src.data, 0600); err != nil {
			return tg.MessageRef{}, err
		}
		s.mu.Lock()
	}
	msg, err := s.addMessage(target.ChannelID, &record{FileName: src.file.Filename, Caption: caption, Size: file.Size, Doc: doc})
	if err != nil {
		delete(s.blobs, doc)
	}
	s.mu.Unlock()
	if err != nil && s.opts.Dir != "" {
		_ = os.Remove(s.docPath(doc))
	}
	return msg.Ref, err
}

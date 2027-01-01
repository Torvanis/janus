package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"regexp"
	"slices"
	"strings"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/capability"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
)

// Editing and combining pictures in Janus Chat.
//
// Every picture on the branch (uploads and pictures replies made) gets a
// short handle, img_1, img_2, … in the order it appears, and the chat model
// sees each one labeled ("[img_2: \"beach.jpg\", attached by the user]").
// The edit_image tool takes an instruction and the handles of one or more
// of those pictures, so "the dog from img_1 on the beach from img_2" is one
// call. Janus loads the pictures from the chat's own file storage (only
// this person's, only this conversation's: a handle is never anything
// else), sends them with the instruction to /v1/images/edits through the
// normal in-process proxy (grants, pricing, quotas, Security Gateway,
// Child Safety and image checks apply exactly as for API traffic), and
// stores the result on the reply like a generated picture.
//
// People simply ask in words ("put the dog from the first picture on the
// beach from the second"); the model maps that to handles.
//
// Whether a model can edit, and how many pictures one edit may take, is
// its capability record (image.edit, image.edit_max_images: administrator
// > measured > provider). Unknown is no.

const (
	// chatEditImageTool is the function tool name.
	chatEditImageTool = "edit_image"
	// chatEditMaxImages bounds the pictures one edit sends, whatever the
	// model allows (each is sent in full in one request).
	chatEditMaxImages = 4
	// chatEditListImages bounds the pictures named in the tool description.
	chatEditListImages = 24
)

// chatImageEditLimit is how many pictures model may take in one edit: 0
// when it cannot edit (or nobody said it can), 1 when it can but its limit
// is not known, else its limit, at most chatEditMaxImages.
func (s *Server) chatImageEditLimit(ctx context.Context, user *store.User, model string) int {
	var p capability.Profile
	if subscription.IsPersonalModel(model) {
		p = s.planCapabilityProfile(ctx, user, model)
	} else {
		resolved, err := s.cachedResolveModel(ctx, model)
		if err != nil || resolved.Model == nil {
			return 0
		}
		p = resolved.Model.CapabilityProfile()
	}
	return imageEditLimit(p)
}

func imageEditLimit(p capability.Profile) int {
	if can, known := p.Bool(adapter.CapImageEdit); !known || !can {
		return 0
	}
	n := int(p.Int(adapter.CapImageEditMax))
	if n <= 0 {
		return 1
	}
	return min(n, chatEditMaxImages)
}

// chatEditModel is one image model that can edit.
type chatEditModel struct {
	Name      string
	MaxImages int
}

// chatEditModels lists the image models this person may edit with (Child
// Safety and hidden models are already left out by chatImageModels).
func (s *Server) chatEditModels(ctx context.Context, user *store.User) []chatEditModel {
	out := []chatEditModel{}
	for _, m := range s.chatImageModels(ctx, user) {
		if n := s.chatImageEditLimit(ctx, user, m); n > 0 {
			out = append(out, chatEditModel{Name: m, MaxImages: n})
		}
	}
	return out
}

// chatEditModelFor picks the model a chat edits pictures with: the chat's
// image model when it can edit (the person's or chat's choice, a plan's own
// model on a plan chat, the administrator's default), else the first
// organization model that can edit. "" (0) = none.
func (s *Server) chatEditModelFor(ctx context.Context, user *store.User, c *store.ChatConversation) (string, int) {
	if m := s.chatImageModelFor(ctx, user, c); m != "" {
		if n := s.chatImageEditLimit(ctx, user, m); n > 0 {
			return m, n
		}
	}
	all := s.chatEditModels(ctx, user)
	if len(all) == 0 {
		return "", 0
	}
	for _, m := range all {
		if !subscription.IsPersonalModel(m.Name) {
			return m.Name, m.MaxImages
		}
	}
	return all[0].Name, all[0].MaxImages
}

// --- handles -----------------------------------------------------------------

// chatImageRefs names the pictures of one branch for the chat model.
type chatImageRefs struct {
	order    []*store.ChatAttachment
	byHandle map[string]*store.ChatAttachment
	handleOf map[string]string // attachment id -> handle
	label    map[string]string // attachment id -> "attached by the user"
}

func (r *chatImageRefs) add(a *store.ChatAttachment, label string) {
	if a == nil || a.Kind != store.ChatAttachmentImage || a.StorageRef == "" || r.handleOf[a.ID] != "" ||
		(a.Status != "" && a.Status != store.ChatAttachmentReady) {
		return
	}
	h := fmt.Sprintf("img_%d", len(r.order)+1)
	r.order = append(r.order, a)
	r.byHandle[h] = a
	r.handleOf[a.ID] = h
	r.label[a.ID] = label
}

// chatBranchImages numbers the pictures on the branch ending at leaf, root
// first, so the handles of earlier turns never change as the chat grows.
// Pictures on other branches (and other chats, other people) get none.
func chatBranchImages(byID map[string]*store.ChatMessage, atts map[string][]*store.ChatAttachment, leaf string) *chatImageRefs {
	r := &chatImageRefs{byHandle: map[string]*store.ChatAttachment{}, handleOf: map[string]string{}, label: map[string]string{}}
	var chain []*store.ChatMessage
	for id := leaf; id != ""; {
		m := byID[id]
		if m == nil {
			break
		}
		chain = append(chain, m)
		id = m.ParentID
	}
	for i := len(chain) - 1; i >= 0; i-- {
		m := chain[i]
		label := "attached by the user"
		if m.Role == store.ChatRoleAssistant {
			label = "made by " + firstNonEmpty(m.ServedModel, m.ModelName, "the assistant")
		}
		for _, a := range atts[m.ID] {
			r.add(a, label)
		}
	}
	return r
}

// note is how a picture is introduced to the model, before the picture.
func (r *chatImageRefs) note(s *Server, a *store.ChatAttachment) string {
	h := r.handleOf[a.ID]
	if h == "" {
		return ""
	}
	return fmt.Sprintf("[%s: %q, %s]", h, s.chatDecrypt(a.FilenameEnc), r.label[a.ID])
}

// --- the tool ------------------------------------------------------------------

// chatEditPlan is the edit_image tool of one run.
type chatEditPlan struct {
	Model string
	Max   int
	Refs  *chatImageRefs
}

func (s *Server) chatEditToolDef(p *chatEditPlan, history bool) map[string]any {
	var list []string
	start := max(0, len(p.Refs.order)-chatEditListImages)
	for _, a := range p.Refs.order[start:] {
		list = append(list, p.Refs.note(s, a))
	}
	limit := "one picture"
	if p.Max > 1 {
		limit = fmt.Sprintf("up to %d pictures", p.Max)
	}
	// Pictures from earlier chats get a handle only once read_chat_file
	// opens them; say the order, or the model guesses a handle and the
	// edit fails.
	earlier := ""
	if history {
		earlier = "Only the pictures listed below have handles. To edit a picture from one of the user's earlier chats, first open it with read_chat_file " +
			"(it then gets its own img_N handle), and call edit_image with that handle afterwards, never in the same step. "
	}
	return fnTool(chatEditImageTool,
		"Edit a picture from this conversation, or combine several into a new one (for example the subject of one placed in the setting of another). "+
			"Use it whenever the user asks to change, fix, restyle or extend a picture shown in this chat, or to combine pictures; use create_image only for a brand-new picture. Never edit or combine pictures by writing code (for example in code execution): the user cannot see files made there. "+
			"Name the pictures by their handles (img_1, img_2, …). This model takes "+limit+" per edit. The result is shown to the user; afterwards reply briefly about it. "+
			earlier+"Pictures in this conversation: "+strings.Join(list, " "),
		map[string]any{
			"instruction": map[string]any{"type": "string", "description": "What to change or how to combine them, in detail. When combining, say which picture gives what (e.g. \"the dog from the first picture sitting on the beach from the second\")."},
			"images":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": p.Max, "description": "Handles of the pictures to use, in the order the instruction refers to them, e.g. [\"img_1\", \"img_2\"]."},
			"size":        map[string]any{"type": "string", "description": "Optional output size, e.g. 1024x1024, 1536x1024 or auto."},
		}, "instruction", "images")
}

var chatEditSizeRe = regexp.MustCompile(`^(auto|[0-9]{3,4}x[0-9]{3,4})$`)

// editImage runs one edit_image call and returns the tool result; every
// refusal is a plain sentence the model passes on.
func (b *chatToolbox) editImage(ctx context.Context, c chatToolCall) string {
	var in struct {
		Instruction string   `json:"instruction"`
		Prompt      string   `json:"prompt"`
		Images      []string `json:"images"`
		Size        string   `json:"size"`
	}
	_ = json.Unmarshal([]byte(c.Arguments), &in)
	instruction := strings.TrimSpace(firstNonEmpty(in.Instruction, in.Prompt))
	p := b.plan.Edit
	b.live.extras.addActivity(chatActivity{Type: chatEditImageTool, Status: "searching", Query: instruction})
	end := func(failed, msg string) string {
		chatToolEnd(ctx, b.live, chatActivity{Type: chatEditImageTool, Query: instruction}, failed)
		return msg
	}
	var images []*store.ChatAttachment
	seen := map[string]bool{}
	for _, h := range in.Images {
		h = strings.ToLower(strings.Trim(strings.TrimSpace(h), "[]\"'"))
		if seen[h] {
			continue
		}
		seen[h] = true
		a := p.Refs.byHandle[h]
		if a == nil {
			return end("the picture was not loaded yet", b.unknownPictureNote(h))
		}
		images = append(images, a)
	}
	size := strings.ToLower(strings.TrimSpace(in.Size))
	if size != "" && !chatEditSizeRe.MatchString(size) {
		size = ""
	}
	switch {
	case instruction == "":
		return end("it was not told what to change", "No picture was edited: the call had no instruction.")
	case len(images) == 0:
		return end("no picture was named", "No picture was edited: name at least one picture by its handle (img_1, img_2, …). "+b.picturesYouCanUse())
	case len(images) > p.Max:
		return end(fmt.Sprintf("this model takes at most %d picture(s) per edit", p.Max),
			fmt.Sprintf("No picture was edited: %s takes at most %d picture(s) per edit and %d were given. Tell the user, or use fewer pictures.", p.Model, p.Max, len(images)))
	case ctx.Err() != nil:
		return end("stopped", "Stopped by the user.")
	case b.imagesMade >= 4:
		return end("a reply can make at most four pictures", "No picture was edited: a reply can make at most four images.")
	}
	out := b.s.chatEditImages(ctx, b.run, b.live, b.user, b.token, p.Model, instruction, size, images, b.borrowed, store.NewID(), b.imagesMade+1)
	switch {
	case out.stored > 0:
		b.imagesMade += out.stored
		return end("", fmt.Sprintf("Edited with %s; the new picture is shown to the user above your reply.", p.Model))
	case out.status == store.ChatStatusStopped || ctx.Err() != nil:
		return end("stopped", "Stopped by the user.")
	case out.status == store.ChatStatusBlocked:
		return end("a safety policy blocked it", "The picture was not made: a safety policy blocked it. Tell the user plainly.")
	case out.errCd == CodeQuotaExceeded:
		note, _ := chatQuotaNote(out.errCd, out.errMsg, "picture")
		return end("a usage limit was reached", note)
	}
	return end(chatPlainReason(out.errMsg, "the image model failed"),
		"The picture could not be edited: "+strings.TrimSuffix(firstNonEmpty(out.errMsg, "the image model failed"), ".")+". Tell the user.")
}

// picturesYouCanUse lists the handles edit_image takes right now.
func (b *chatToolbox) picturesYouCanUse() string {
	p := b.plan.Edit
	if len(p.Refs.order) == 0 {
		return "No pictures are loaded in this conversation yet."
	}
	var list []string
	start := max(0, len(p.Refs.order)-chatEditListImages)
	for _, a := range p.Refs.order[start:] {
		list = append(list, p.Refs.note(b.s, a))
	}
	return "Pictures you can use now: " + strings.Join(list, " ") + "."
}

// unknownPictureNote is the tool result for a handle that is not loaded:
// what IS available, and how to load a picture from an earlier chat.
func (b *chatToolbox) unknownPictureNote(h string) string {
	msg := fmt.Sprintf("No picture was edited: %q is not a picture loaded in this conversation. %s", h, b.picturesYouCanUse())
	if b.plan.Assist.History {
		msg += " If the user means a picture from an earlier chat, open it first: find the chat with search_chats, list its files with read_chat," +
			" then open the picture with read_chat_file, which gives it an img_N handle. Then call edit_image again with that new handle."
	} else {
		msg += " Pictures from other chats cannot be used here; ask the user to attach the picture."
	}
	return msg + " Do not tell the user the picture was edited."
}

// chatEditImages sends the pictures and the instruction to model as one
// /v1/images/edits request through the gateway (its own metered request
// requestID) and stores the result on the run's reply.
func (s *Server) chatEditImages(ctx context.Context, run *store.ChatRun, live *chatLiveRun, user *store.User, token *store.Token,
	model, instruction, size string, images []*store.ChatAttachment, borrowed map[string]bool, requestID string, first int) chatImageResult {
	fail := func(code, msg string) chatImageResult {
		return chatImageResult{status: store.ChatStatusError, errCd: code, errMsg: msg}
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("model", model)
	_ = w.WriteField("prompt", instruction)
	_ = w.WriteField("n", "1")
	if size != "" {
		_ = w.WriteField("size", size)
	}
	// One picture goes in "image" (every engine takes it); several in
	// "image[]", which OpenAI requires and vLLM-Omni accepts.
	field := "image"
	if len(images) > 1 {
		field = "image[]"
	}
	for i, a := range images {
		// This person's own picture: from this conversation, or one this
		// reply opened from their earlier chat (read_chat_file).
		if a.UserID != user.ID || (a.ConversationID != run.ConversationID && !borrowed[a.ID]) {
			return fail("chat.image_not_found", "That picture is not part of this conversation.")
		}
		data, err := s.chatReadBlob(ctx, a.StorageRef)
		if err != nil {
			s.Logger.Warn("chat edit image: read picture", "error", err.Error(), "attachment_id", a.ID)
			return fail("chat.image_unavailable", "A picture could not be read from file storage.")
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename="image-%d%s"`, field, i+1, chatImageExt(data)))
		h.Set("Content-Type", a.MIME)
		part, err := w.CreatePart(h)
		if err != nil {
			return fail("chat.internal", "The edit could not be started.")
		}
		_, _ = part.Write(data)
	}
	if w.Close() != nil {
		return fail("chat.internal", "The edit could not be started.")
	}
	payload := body.Bytes()
	if int64(len(payload)) > maxInMemoryBody-chatRequestHeadroom {
		return fail("chat.image_too_large", "The pictures are too large to send together; use fewer or smaller pictures.")
	}
	req, err := chatProxyRequestPath(ctx, user, token, requestID, chatAgentFor(ctx, requestID, chatMediaClientApp), "/v1/images/edits", payload)
	if err != nil {
		return fail("chat.internal", "The edit could not be started.")
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	return s.chatImageRequest(ctx, run, live, user, model, req, requestID, first)
}

// chatEditLaterNote tells the model, in a chat with no pictures yet, that it
// can edit pictures once there is one.
const chatEditLaterNote = "You can also edit or combine pictures: once the user attaches a picture, or after you make one with create_image, " +
	"an edit_image tool becomes available. If the user asks you to change or combine pictures they have not attached yet, ask them to attach them; " +
	"do not say you cannot edit pictures."

// chatEditPlanFor decides the edit_image tool of a run (nil = none): the
// chat makes pictures and an image model that can edit is available. The
// tool is offered once there are pictures to edit: the branch's, or ones
// opened from an earlier chat during the reply (read_chat_file).
func (s *Server) chatEditPlanFor(ctx context.Context, user *store.User, c *store.ChatConversation, tools []string,
	byID map[string]*store.ChatMessage, atts map[string][]*store.ChatAttachment, leaf string) *chatEditPlan {
	if !slices.Contains(tools, store.ChatToolImage) {
		return nil
	}
	refs := chatBranchImages(byID, atts, leaf)
	model, limit := s.chatEditModelFor(ctx, user, c)
	if limit == 0 {
		return nil
	}
	return &chatEditPlan{Model: model, Max: limit, Refs: refs}
}

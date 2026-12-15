<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRoomStore } from '../stores/room'
import { useI18n } from '../lib/i18n'
import RoomDialog from './RoomDialog.vue'
const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ close: [] }>()
const store = useRoomStore()
const { t, errorText } = useI18n()
const copied = ref(false)
const shareURL = computed(() => {
  const url = new URL(window.location.href)
  url.hash = store.invitation ? `invite=${encodeURIComponent(store.invitation)}` : ''
  return url.toString()
})
async function copy(): Promise<void> {
  try { await navigator.clipboard.writeText(shareURL.value); copied.value = true }
  catch (cause) { store.failTransient(cause) }
}
const copiedGuestLink = ref('')
watch(() => props.open, open => { if (open) { copied.value = false; copiedGuestLink.value = ''; void store.loadGuestInvites() } })
async function newGuestLink(): Promise<void> {
  const invite = await store.createGuestInvite()
  if (invite?.shareURL) await copyGuestLink(invite.shareURL, invite.inviteID)
}
async function copyGuestLink(url: string, inviteID: string): Promise<void> {
  try { await navigator.clipboard.writeText(url); copiedGuestLink.value = inviteID }
  catch { /* The link stays visible to copy by hand. */ }
}
function expiry(value: string): string {
  return new Date(value).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'short' })
}
</script>
<template>
  <RoomDialog :open="open" :title="t('shareRoom')" @close="emit('close')">
    <p>{{ t(store.invitation ? 'shareInviteHint' : 'shareMemberHint') }}</p>
    <div class="share-address">{{ shareURL }}</div>
    <section v-if="store.canInviteGuests" class="guest-invites">
      <h3>{{ t('inviteGuests') }}</h3>
      <p>{{ t('guestInviteHint', { minutes: store.room?.guestIdleMinutes || 10 }) }}</p>
      <div v-if="store.lastGuestInvite?.shareURL" class="share-address">{{ store.lastGuestInvite.shareURL }}</div>
      <ul class="guest-invite-list">
        <li v-for="invite in store.guestInvites" :key="invite.inviteID">
          <span>{{ invite.label || t('guestLinkUses', { used: invite.useCount, max: invite.maxUses, date: expiry(invite.expiresAt) }) }}</span>
          <button v-if="store.lastGuestInvite?.inviteID === invite.inviteID && store.lastGuestInvite.shareURL" class="secondary-button compact" @click="copyGuestLink(store.lastGuestInvite.shareURL, invite.inviteID)"><i aria-hidden="true" class="mdi mdi-content-copy" />{{ t(copiedGuestLink === invite.inviteID ? 'copied' : 'copy') }}</button>
          <button class="secondary-button compact" @click="store.revokeGuestInvite(invite.inviteID)">{{ t('revokeLink') }}</button>
        </li>
      </ul>
      <button class="secondary-button" :disabled="store.busy" @click="newGuestLink"><i aria-hidden="true" class="mdi mdi-account-plus-outline" />{{ t('createGuestLink') }}</button>
    </section>
    <p v-if="store.error" class="media-error" role="alert">{{ errorText(store.errorCode) }}</p><div class="dialog-actions">
      <a v-if="store.canManage && !store.invitation" class="secondary-button" :href="store.adminURL">{{ t('admin') }}</a>
      <button class="secondary-button" @click="copy"><i aria-hidden="true" class="mdi mdi-content-copy" />{{ t(copied ? 'copied' : 'copy') }}</button>
      <a v-if="store.deepLink" class="primary-button" :href="store.deepLink">{{ t('musicMate') }}</a>
    </div>
  </RoomDialog>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { readGuestName, useRoomStore } from '../stores/room'
import { useI18n } from '../lib/i18n'
import LanguageSelector from './LanguageSelector.vue'
const store = useRoomStore()
const { t, errorText } = useI18n()
const name = ref(readGuestName())
async function submit(): Promise<void> {
  if (!store.busy) await store.joinAsGuest(name.value)
}
</script>
<template>
  <main class="login-shell">
    <section class="login-art" aria-hidden="true"><div class="record-orbit"><i aria-hidden="true" class="mdi mdi-access-point" /></div></section>
    <section class="login-panel" aria-labelledby="guest-title">
      <LanguageSelector /><div class="room-mark"><i aria-hidden="true" class="mdi mdi-headphones" /></div>
      <h1 id="guest-title">{{ t('guestTitle') }}</h1><p>{{ t('guestHint') }}</p>
      <form @submit.prevent="submit">
        <label><span>{{ t('guestName') }}</span><span class="field-wrap"><i aria-hidden="true" class="mdi mdi-account-outline" /><input v-model="name" maxlength="32" autocomplete="nickname" :placeholder="t('guestNameHint')" /></span></label>
        <p v-if="store.error" class="inline-error" role="alert">{{ errorText(store.errorCode) }}</p>
        <button class="primary-button login-button" type="submit" :disabled="store.busy"><span v-if="store.busy" class="spinner" />{{ t(store.busy ? 'loading' : 'guestJoin') }}</button>
        <button class="secondary-button" type="button" @click="store.phase = 'login'">{{ t('guestMemberLogin') }}</button>
      </form>
    </section>
  </main>
</template>
